package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestUnmatchedWildcards(t *testing.T) {
	matched := map[string]bool{"./a": true, "./a/...": true}
	list := func(pats []string) (map[string]bool, error) {
		for _, p := range pats {
			if p == "./broken/..." {
				return nil, errors.New("go list failed or timed out")
			}
		}
		return matched, nil
	}
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"./a", "./empty/..."}, []string{"./empty/..."}},
		{[]string{"-json", "./a/...", "./empty/...", "./also/..."}, []string{"./empty/...", "./also/..."}},
		{[]string{"./a", "./a/..."}, nil},
		{[]string{"./empty/..."}, nil},         // alone: the driver reports it
		{[]string{"./a", "./broken/..."}, nil}, // could not ask: no claim
		{[]string{"./a", "./plain"}, nil},      // not a wildcard
		{[]string{"-V=full", "./a", "./empty/..."}, nil},
		{[]string{"-flags=false", "./a", "./empty/..."}, []string{"./empty/..."}},
		{[]string{"-flags", "-flags=false", "./a", "./empty/..."}, []string{"./empty/..."}},
		{[]string{"-flags=false", "-flags", "./a", "./empty/..."}, nil},
		{[]string{"-h=false", "./a", "./empty/..."}, []string{"./empty/..."}},
		{[]string{"-help=false", "./a", "./empty/..."}, []string{"./empty/..."}},
		{[]string{"help", "./empty/..."}, nil},
		{[]string{"help", "./a", "./empty/..."}, nil},
		{[]string{"--", "help", "./empty/..."}, nil},
		{[]string{"--", "./a", "./empty/..."}, []string{"./empty/..."}},
		{[]string{"-tags", "x", "./a", "./empty/..."}, []string{"./empty/..."}},
	} {
		if got := unmatchedWildcards(tc.args, list); !slices.Equal(got, tc.want) {
			t.Errorf("unmatchedWildcards(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestGoListOnThisModule(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{"go.mod": "module example.com/m\n\ngo 1.24\n", "a/a.go": "package a\n"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	got, err := goListMatches([]string{"./a", "./empty/...", "./a/..."})
	if err != nil || !got["./a"] || !got["./a/..."] || got["./empty/..."] {
		t.Errorf("one go list over three patterns: %v, %v", got, err)
	}
}
