package gusseterr_test

import (
	"bufio"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

const gussetModulePath = "github.com/bharathvbcr/gusset"

var (
	// Matches all three Go pseudo-version forms:
	//   vX.0.0-YYYYMMDDHHMMSS-12hex
	//   vX.Y.Z-0.YYYYMMDDHHMMSS-12hex
	//   vX.Y.Z-pre.0.YYYYMMDDHHMMSS-12hex
	goPseudoVersionRe = regexp.MustCompile(`^v\d+\.\d+\.\d+-(?:0\.|[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*\.0\.)?\d{14}-([0-9a-f]{12})$`)

	// Matches tagged semver versions (vX.Y.Z with optional prerelease/build metadata).
	goSemverTagRe = regexp.MustCompile(`^v\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)

	fullCommitHexRe = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

func parseGoModGussetVersion(goMod string) (string, error) {
	var (
		inRequire bool
		found     []string
	)
	scanner := bufio.NewScanner(strings.NewReader(goMod))
	for scanner.Scan() {
		line := scanner.Text()
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if inRequire {
			if line == ")" {
				inRequire = false
				continue
			}
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == gussetModulePath {
				found = append(found, fields[1])
			}
			continue
		}
		if strings.HasPrefix(line, "require") {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "require"))
			if rest == "(" {
				inRequire = true
				continue
			}
			fields := strings.Fields(rest)
			if len(fields) >= 2 && fields[0] == gussetModulePath {
				found = append(found, fields[1])
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("scan go.mod: %w", err)
	}
	if len(found) == 0 {
		return "", fmt.Errorf("go.mod does not require %s", gussetModulePath)
	}
	if len(found) > 1 {
		return "", fmt.Errorf("go.mod has multiple %s require entries: %v", gussetModulePath, found)
	}
	return found[0], nil
}

func parseCargoLockGussetSource(cargoLock string) (string, error) {
	var (
		inPackage bool
		pkgName   string
		pkgSource string
		matches   []string
	)
	flush := func() {
		if inPackage && pkgName == "gusset" {
			matches = append(matches, pkgSource)
		}
		pkgName = ""
		pkgSource = ""
	}

	scanner := bufio.NewScanner(strings.NewReader(cargoLock))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line == "[[package]]" {
			flush()
			inPackage = true
			continue
		}
		if strings.HasPrefix(line, "[") {
			flush()
			inPackage = false
			continue
		}
		if !inPackage {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = v[1 : len(v)-1]
		}
		switch k {
		case "name":
			pkgName = v
		case "source":
			pkgSource = v
		}
	}
	flush()
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("scan rust/Cargo.lock: %w", err)
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("rust/Cargo.lock has no [[package]] entry for gusset")
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("rust/Cargo.lock has %d [[package]] entries for gusset; expected 1", len(matches))
	}
	if matches[0] == "" {
		return "", fmt.Errorf("rust/Cargo.lock gusset package has no source URI (floating path dependency); pin a git rev or tag in rust/gusset-engine/Cargo.toml and regenerate rust/Cargo.lock")
	}
	return matches[0], nil
}

type cargoGitSource struct {
	tag    string
	rev    string
	commit string
}

func parseCargoGitSource(source string) (cargoGitSource, error) {
	if !strings.HasPrefix(source, "git+") {
		return cargoGitSource{}, fmt.Errorf("rust/Cargo.lock gusset source %q is not a git+ URI", source)
	}
	u, err := url.Parse(strings.TrimPrefix(source, "git+"))
	if err != nil {
		return cargoGitSource{}, fmt.Errorf("parse rust/Cargo.lock gusset source %q: %w", source, err)
	}
	repoPath := strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(u.Path), "/"), ".git")
	if !strings.EqualFold(u.Host, "github.com") || repoPath != "/bharathvbcr/gusset" {
		return cargoGitSource{}, fmt.Errorf("rust/Cargo.lock gusset source %q does not point to github.com/bharathvbcr/gusset", source)
	}
	commit := strings.ToLower(u.Fragment)
	if !fullCommitHexRe.MatchString(commit) {
		return cargoGitSource{}, fmt.Errorf("rust/Cargo.lock gusset source %q has invalid commit fragment %q", source, u.Fragment)
	}
	q := u.Query()
	rev := strings.ToLower(q.Get("rev"))
	if rev != "" && !strings.HasPrefix(commit, rev) {
		return cargoGitSource{}, fmt.Errorf("rust/Cargo.lock gusset source %q has rev=%s inconsistent with resolved commit %s", source, rev, commit)
	}
	return cargoGitSource{
		tag:    q.Get("tag"),
		rev:    rev,
		commit: commit,
	}, nil
}

// verifyGussetParity checks that the github.com/bharathvbcr/gusset version in
// go.mod matches the gusset git source recorded in rust/Cargo.lock.
//
// For Go pseudo-versions (vX.Y.Z-...-<12-hex>), the 12-hex commit prefix must
// match the resolved commit fragment in Cargo.lock.
// For tagged semver releases (vX.Y.Z), Cargo.lock must either record a matching
// tag=vX.Y.Z query parameter or resolve to the commit returned by resolveTag.
func verifyGussetParity(goMod, cargoLock string, resolveTag func(tag string) (string, error)) error {
	goVersion, err := parseGoModGussetVersion(goMod)
	if err != nil {
		return err
	}
	source, err := parseCargoLockGussetSource(cargoLock)
	if err != nil {
		return err
	}
	gitSrc, err := parseCargoGitSource(source)
	if err != nil {
		return err
	}

	if m := goPseudoVersionRe.FindStringSubmatch(goVersion); m != nil {
		wantPrefix := strings.ToLower(m[1])
		if !strings.HasPrefix(gitSrc.commit, wantPrefix) {
			return fmt.Errorf(
				"gusset revision mismatch: go.mod pins %s (commit %s), but rust/Cargo.lock pins %s (source %q); update rust/gusset-engine/Cargo.toml and regenerate rust/Cargo.lock to match go.mod",
				goVersion, wantPrefix, gitSrc.commit[:12], source,
			)
		}
		return nil
	}

	if goSemverTagRe.MatchString(goVersion) {
		if gitSrc.tag != "" {
			if gitSrc.tag != goVersion {
				return fmt.Errorf(
					"gusset tag mismatch: go.mod pins %s, but rust/Cargo.lock pins tag=%s (commit %s); update rust/gusset-engine/Cargo.toml to tag = %q and regenerate rust/Cargo.lock",
					goVersion, gitSrc.tag, gitSrc.commit[:12], goVersion,
				)
			}
			return nil
		}
		if resolveTag != nil {
			resolved, err := resolveTag(goVersion)
			if err != nil {
				return fmt.Errorf("resolve gusset tag %s: %w", goVersion, err)
			}
			resolved = strings.ToLower(strings.TrimSpace(resolved))
			if !fullCommitHexRe.MatchString(resolved) {
				return fmt.Errorf("resolved commit %q for gusset tag %s is not a 40-hex SHA", resolved, goVersion)
			}
			if gitSrc.commit != resolved {
				return fmt.Errorf(
					"gusset tag commit mismatch: go.mod pins %s (resolved %s), but rust/Cargo.lock pins %s; update rust/gusset-engine/Cargo.toml and regenerate rust/Cargo.lock",
					goVersion, resolved[:12], gitSrc.commit[:12],
				)
			}
			return nil
		}
		return fmt.Errorf(
			"gusset tag mismatch: go.mod pins tagged release %s, but rust/Cargo.lock has no tag= query parameter (source %q); pin tag = %q in rust/gusset-engine/Cargo.toml and regenerate rust/Cargo.lock",
			goVersion, source, goVersion,
		)
	}

	return fmt.Errorf("unrecognized gusset version %q in go.mod", goVersion)
}

func TestGussetVersionParity(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed")
	}
	repoRoot := filepath.Join(filepath.Dir(thisFile), "..", "..")

	goModBytes, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	cargoLockBytes, err := os.ReadFile(filepath.Join(repoRoot, "rust", "Cargo.lock"))
	if err != nil {
		t.Fatalf("read rust/Cargo.lock: %v", err)
	}

	if err := verifyGussetParity(string(goModBytes), string(cargoLockBytes), nil); err != nil {
		t.Fatal(err)
	}
}

func TestGussetVersionParityCases(t *testing.T) {
	const (
		commitA = "4bf426aeaa18a3f70908b87f7385835be553bd9a"
		commitB = "0ab48cae95fe126b94cc02189b88f47f36da19f1"
	)

	makeGoMod := func(version string) string {
		return fmt.Sprintf("module github.com/bharathvbcr/gosree\n\ngo 1.27\n\nrequire (\n\tgithub.com/bharathvbcr/gusset %s\n)\n", version)
	}
	makeCargoLock := func(sourceLine string) string {
		if sourceLine != "" {
			sourceLine = "\n" + sourceLine
		}
		return fmt.Sprintf("version = 4\n\n[[package]]\nname = \"gusset\"\nversion = \"0.0.3\"%s\n", sourceLine)
	}

	tests := []struct {
		name       string
		goMod      string
		cargoLock  string
		resolveTag func(string) (string, error)
		wantErr    string
	}{
		{
			name:      "matching pseudo-version with rev",
			goMod:     makeGoMod("v0.0.4-0.20261205023559-4bf426aeaa18"),
			cargoLock: makeCargoLock(`source = "git+https://github.com/bharathvbcr/gusset.git?rev=` + commitA + `#` + commitA + `"`),
		},
		{
			name:      "matching base-0 pseudo-version",
			goMod:     "module github.com/bharathvbcr/gosree\n\nrequire github.com/bharathvbcr/gusset v0.0.0-20261205023559-4bf426aeaa18\n",
			cargoLock: makeCargoLock(`source = "git+https://github.com/bharathvbcr/gusset.git?rev=` + commitA + `#` + commitA + `"`),
		},
		{
			name:      "matching prerelease pseudo-version",
			goMod:     makeGoMod("v0.0.4-rc1.0.20261205023559-4bf426aeaa18"),
			cargoLock: makeCargoLock(`source = "git+https://github.com/bharathvbcr/gusset.git?rev=` + commitA + `#` + commitA + `"`),
		},
		{
			name:      "mismatched pseudo-version fails",
			goMod:     makeGoMod("v0.0.4-0.20261110083725-0ab48cae95fe"),
			cargoLock: makeCargoLock(`source = "git+https://github.com/bharathvbcr/gusset.git?rev=` + commitA + `#` + commitA + `"`),
			wantErr:   "gusset revision mismatch",
		},
		{
			name:      "matching tagged semver release via tag query param",
			goMod:     makeGoMod("v0.0.4"),
			cargoLock: makeCargoLock(`source = "git+https://github.com/bharathvbcr/gusset.git?tag=v0.0.4#` + commitA + `"`),
		},
		{
			name:      "mismatched tagged semver release fails",
			goMod:     makeGoMod("v0.0.4"),
			cargoLock: makeCargoLock(`source = "git+https://github.com/bharathvbcr/gusset.git?tag=v0.0.3#` + commitB + `"`),
			wantErr:   "gusset tag mismatch",
		},
		{
			name:      "matching tagged semver release via resolved commit",
			goMod:     makeGoMod("v0.0.4"),
			cargoLock: makeCargoLock(`source = "git+https://github.com/bharathvbcr/gusset.git?rev=` + commitA + `#` + commitA + `"`),
			resolveTag: func(tag string) (string, error) {
				if tag != "v0.0.4" {
					return "", fmt.Errorf("unexpected tag %s", tag)
				}
				return commitA, nil
			},
		},
		{
			name:      "mismatched tagged semver release via resolved commit fails",
			goMod:     makeGoMod("v0.0.4"),
			cargoLock: makeCargoLock(`source = "git+https://github.com/bharathvbcr/gusset.git?rev=` + commitB + `#` + commitB + `"`),
			resolveTag: func(string) (string, error) {
				return commitA, nil
			},
			wantErr: "gusset tag commit mismatch",
		},
		{
			name:      "tagged semver release without tag query param or resolver fails",
			goMod:     makeGoMod("v0.0.4"),
			cargoLock: makeCargoLock(`source = "git+https://github.com/bharathvbcr/gusset.git?rev=` + commitA + `#` + commitA + `"`),
			wantErr:   "no tag= query parameter",
		},
		{
			name:      "floating path dependency with no source fails",
			goMod:     makeGoMod("v0.0.4-0.20261205023559-4bf426aeaa18"),
			cargoLock: makeCargoLock(""),
			wantErr:   "no source URI",
		},
		{
			name:      "wrong git repository URL fails",
			goMod:     makeGoMod("v0.0.4-0.20261205023559-4bf426aeaa18"),
			cargoLock: makeCargoLock(`source = "git+https://github.com/other/gusset.git?rev=` + commitA + `#` + commitA + `"`),
			wantErr:   "does not point to github.com/bharathvbcr/gusset",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyGussetParity(tc.goMod, tc.cargoLock, tc.resolveTag)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}
