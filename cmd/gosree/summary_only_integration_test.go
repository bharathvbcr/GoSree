package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSummaryOnlyStandaloneAndUnitcheckerIntegration(t *testing.T) {
	bin := buildGosreeBinary(t)
	dir := t.TempDir()

	files := map[string]string{
		"go.mod": "module example.com/intmod\n\ngo 1.25\n",
		"dep/dep.go": `package dep

import "errors"

type Data struct{ N int }

//gosree:iso d
func Consume(d *Data) {
	go func(x *Data) { _ = x.N }(d)
}

type MyErr struct{ S string }

func (e *MyErr) Error() string { return e.S }

func MaybeNil(b bool) *MyErr {
	if b {
		return nil
	}
	return &MyErr{S: "err"}
}

func fail() error { return errors.New("boom") }

var DepGlobal int

func DepOnlyBugs() {
	DepGlobal = 42 // SAFE006 in dep only
	fail()         // ERR001 in dep only
}
`,
		"root/root.go": `package root

import "example.com/intmod/dep"

func UseDep(b bool) error {
	d := &dep.Data{N: 1}
	dep.Consume(d)
	_ = d.N // SAFE003 via dep FuncFact.Iso
	return dep.MaybeNil(b) // ERR004 via dep errcheck FuncFact
}
`,
	}

	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	checkOutput := func(mode string, out string) {
		t.Helper()
		if !strings.Contains(out, "SAFE003") {
			t.Errorf("%s: expected SAFE003 from cross-package dep FuncFact, got:\n%s", mode, out)
		}
		if !strings.Contains(out, "ERR004") {
			t.Errorf("%s: expected ERR004 from cross-package dep errcheck FuncFact, got:\n%s", mode, out)
		}
		if strings.Contains(out, "dep.go") {
			t.Errorf("%s: unexpected diagnostic on non-root dependency dep.go:\n%s", mode, out)
		}
	}

	// 1. Standalone gosree ./root
	cmdStandalone := exec.Command(bin, "./root")
	cmdStandalone.Dir = dir
	outStandalone, err := cmdStandalone.CombinedOutput()
	if err == nil {
		t.Fatalf("standalone: expected non-zero exit due to findings, got exit 0:\n%s", string(outStandalone))
	}
	checkOutput("standalone", string(outStandalone))

	// 2. go vet -vettool=<bin> ./root (unitchecker with VetxOnly on dep)
	cmdVet := exec.Command("go", "vet", "-vettool="+bin, "./root")
	cmdVet.Dir = dir
	outVet, err := cmdVet.CombinedOutput()
	if err == nil {
		t.Fatalf("go vet: expected non-zero exit due to findings, got exit 0:\n%s", string(outVet))
	}
	checkOutput("go vet -vettool", string(outVet))
}

func buildGosreeBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "gosree")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/gosree: %v\n%s", err, string(out))
	}
	return bin
}
