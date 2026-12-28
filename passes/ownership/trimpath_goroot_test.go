package ownership

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIsStdlibPkgPathTrimpathHelper(t *testing.T) {
	if os.Getenv("GOSREE_TRIMPATH_HELPER") != "1" {
		t.Skip("helper test invoked by TestIsStdlibPkgPathTrimpath")
	}
	if os.Getenv("GOROOT") != "" {
		t.Fatalf("expected GOROOT to be unset in helper, got %q", os.Getenv("GOROOT"))
	}
	for _, pkg := range []string{"fmt", "net/http", "sync"} {
		if !isStdlibPkgPath(pkg) {
			t.Errorf("isStdlibPkgPath(%q) = false under -trimpath with GOROOT unset, want true", pkg)
		}
	}
	for _, pkg := range []string{"", "example.com/foo", "fmt/../net", "../src/fmt"} {
		if isStdlibPkgPath(pkg) {
			t.Errorf("isStdlibPkgPath(%q) = true, want false", pkg)
		}
	}
}

func TestIsStdlibPkgPathTrimpath(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	testBin := filepath.Join(t.TempDir(), "ownership.test")
	buildCmd := exec.CommandContext(ctx, "go", "test", "-trimpath", "-c", "-o", testBin, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go test -trimpath -c failed: %v\n%s", err, string(out))
	}

	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOROOT=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GOSREE_TRIMPATH_HELPER=1")

	runCmd := exec.CommandContext(ctx, testBin, "-test.v", "-test.run=^TestIsStdlibPkgPathTrimpathHelper$")
	runCmd.Env = env
	if out, err := runCmd.CombinedOutput(); err != nil {
		t.Fatalf("trimpath ownership helper failed with GOROOT unset: %v\n%s", err, string(out))
	}
}
