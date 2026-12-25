// Package ci_test checks the lint pipeline script itself.
package ci_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// pinSites are the files lint.sh pin-parity reads, relative to the repository root.
var pinSites = []string{
	"go.mod",
	".github/workflows/ci.yml",
	".github/workflows/leading-edge.yml",
	".github/workflows/nightly-fuzz.yml",
	"README.md",
	"docs/ERROR_DISCIPLINE.md",
	"docs/TOOLING_AND_ERASURE.md",
}

// runLint runs lint.sh over root with extra environment entries.
func runLint(t *testing.T, root string, env []string, args ...string) (string, error) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	cmd := exec.Command(sh, append([]string{"lint.sh"}, args...)...)
	cmd.Env = append(append(os.Environ(), "LINT_ROOT="+root, "LINT_SKIP="), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func gussetPin(t *testing.T) string {
	t.Helper()
	for line := range strings.Lines(readFile(t, "versions.env")) {
		if pin, ok := strings.CutPrefix(strings.TrimSpace(line), "GUSSET_PIN="); ok {
			return pin
		}
	}
	t.Fatal("versions.env has no GUSSET_PIN")
	return ""
}

// TestPinParity checks that every place naming the gusset commit agrees with versions.env, and that
// the step fails when any single one of them drifts.
func TestPinParity(t *testing.T) {
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := runLint(t, repo, nil, "pin-parity"); err != nil {
		t.Fatalf("the repository's own pins disagree: %v\n%s", err, out)
	}
	pin := gussetPin(t)
	for _, drift := range pinSites {
		t.Run(drift, func(t *testing.T) {
			root := t.TempDir()
			for _, name := range pinSites {
				text := readFile(t, filepath.Join(repo, name))
				if name == drift {
					stale := strings.ReplaceAll(text, pin[:7], "0ab48ca")
					if stale == text {
						t.Fatalf("%s does not name %s", name, pin[:7])
					}
					text = stale
				}
				dst := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dst, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			out, err := runLint(t, root, nil, "pin-parity")
			if err == nil || !strings.Contains(out, "::error::pin-parity: "+drift) {
				t.Errorf("a stale pin in %s was not reported (err = %v):\n%s", drift, err, out)
			}
		})
	}
}

// TestInstallRefusesWrongChecksum gives the installer fake downloads whose contents do not match
// versions.env: nothing may be installed and the exit status must say so.
func TestInstallRefusesWrongChecksum(t *testing.T) {
	bin, root := t.TempDir(), t.TempDir()
	log := filepath.Join(root, "installed")
	for name, script := range map[string]string{
		"go": `#!/bin/sh
case "$1" in
mod) printf '{\n\t"Sum": "h1:bogus="\n}\n' ;;
install) echo "go $*" >>"$FAKE_LOG" ;;
esac
`,
		"cargo": "#!/bin/sh\necho \"cargo $*\" >>\"$FAKE_LOG\"\n",
		"curl": `#!/bin/sh
while [ $# -gt 0 ]; do
	[ "$1" = -o ] && echo bogus >"$2"
	shift
done
`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runLint(t, root, []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FAKE_LOG=" + log,
		"LINT_INSTALL_DIR=" + filepath.Join(root, "tools"),
	}, "install")
	if err == nil {
		t.Errorf("install succeeded on mismatching checksums:\n%s", out)
	}
	if n := strings.Count(out, "not installed"); n != 3 {
		t.Errorf("got %d refusals, want 3:\n%s", n, out)
	}
	if b, err := os.ReadFile(log); err == nil {
		t.Errorf("an unverified tool was installed: %s", b)
	}
}
