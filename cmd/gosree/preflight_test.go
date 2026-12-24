package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/gosree/internal/pipeline"
)

func pipelineAnalyzerNames() []string {
	var names []string
	for _, a := range pipeline.Analyzers() {
		names = append(names, a.Name)
	}
	return names
}

var testAnalyzers = pipelineAnalyzerNames()

func allPassesOnArgs(names []string) []string {
	args := make([]string, 0, len(names)+1)
	for _, n := range names {
		args = append(args, "-"+n+"=true")
	}
	return append(args, "./...")
}

func TestParseCommandLine(t *testing.T) {
	allOn := allPassesOnArgs(testAnalyzers)
	for _, c := range []struct {
		name        string
		args        []string
		want        []string // arguments left for the driver
		tags        []string
		flagEnd     int
		meta        bool
		unknownFlag bool
		warnWith    []string // a substring of each warning, in order
	}{
		{name: "plain", args: []string{"./..."}, want: []string{"./..."}, flagEnd: 0},
		{name: "tags equals", args: []string{"-tags=a,b", "./..."}, want: []string{"./..."}, tags: []string{"a", "b"}, flagEnd: 0},
		{name: "tags space", args: []string{"-tags", "a", "-c", "2", "./..."}, want: []string{"-c", "2", "./..."}, tags: []string{"a"}, flagEnd: 2},
		{name: "tags repeated merged and deduped", args: []string{"-tags=foo,bar", "-tags", "bar,baz_1.2", "./..."}, want: []string{"./..."}, tags: []string{"foo", "bar", "baz_1.2"}, flagEnd: 0},
		{name: "tags empty skipped", args: []string{"-tags=", "-tags=,,", "./..."}, want: []string{"./..."}, flagEnd: 0},
		{name: "json", args: []string{"-json", "./..."}, want: []string{"-json", "./..."}, flagEnd: 1},
		{name: "json false", args: []string{"-json=false", "./..."}, want: []string{"-json=false", "./..."}, flagEnd: 1},
		{name: "tests off", args: []string{"-test=false", "./..."}, want: []string{"-test=false", "./..."}, flagEnd: 1, warnWith: []string{"-test=false"}},
		{name: "one pass off", args: []string{"-safeunsafe=false", "./..."}, want: []string{"-safeunsafe=false", "./..."}, flagEnd: 1, warnWith: []string{"-safeunsafe (SAFE001"}},
		{name: "one pass named", args: []string{"-borrow", "./..."}, want: []string{"-borrow", "./..."}, flagEnd: 1, warnWith: []string{"-safeannot"}},
		{name: "ownership pass off mentions SAFE010", args: []string{"-safeownership=false", "./..."}, want: []string{"-safeownership=false", "./..."}, flagEnd: 1, warnWith: []string{"SAFE010"}},
		{name: "pass on", args: allOn, want: allOn, flagEnd: len(testAnalyzers)},
		{name: "fix off", args: []string{"-fix=false", "./..."}, want: []string{"-fix=false", "./..."}, flagEnd: 1},
		{name: "flags after the pattern are packages", args: []string{"./...", "-fix"}, want: []string{"./...", "-fix"}, flagEnd: 0},
		{name: "version", args: []string{"-V=full"}, want: []string{"-V=full"}, flagEnd: 1, meta: true},
		{name: "flags", args: []string{"-flags"}, want: []string{"-flags"}, flagEnd: 1, meta: true},
		{name: "flags with tags value still prints flags", args: []string{"-flags", "-tags", "-flags=false"}, want: []string{"-flags", "-tags", "-flags=false"}, flagEnd: 3, meta: true},
		{name: "help", args: []string{"-h"}, want: []string{"-h"}, flagEnd: 1, meta: true},
		{name: "help with tags keeps original flagEnd", args: []string{"-tags", "a", "-h", "./..."}, want: []string{"-tags", "a", "-h", "./..."}, flagEnd: 3, meta: true},
		{name: "help subcommand", args: []string{"help", "./empty/..."}, want: []string{"help", "./empty/..."}, flagEnd: 0, meta: true},
		{name: "help subcommand after separator", args: []string{"--", "help"}, want: []string{"--", "help"}, flagEnd: 0, meta: true},
		{name: "help false is dropped", args: []string{"-h=false", "-json", "./..."}, want: []string{"-json", "./..."}, flagEnd: 1},
		{name: "long help false is dropped", args: []string{"--help=0", "./..."}, want: []string{"./..."}, flagEnd: 0},
		{name: "flags false keeps checking", args: []string{"-flags=false", "-json", "-tags=a", "./..."}, want: []string{"-flags=false", "-json", "./..."}, tags: []string{"a"}, flagEnd: 2},
		// The driver reads -flags after parsing the whole command line, so its last value decides.
		{name: "flags then flags false keeps checking", args: []string{"-flags", "-flags=false", "-json", "-tags=foo", "./..."}, want: []string{"-flags", "-flags=false", "-json", "./..."}, tags: []string{"foo"}, flagEnd: 3},
		{name: "flags then flags false still warns", args: []string{"-flags=1", "-flags=0", "-test=false", "./..."}, want: []string{"-flags=1", "-flags=0", "-test=false", "./..."}, flagEnd: 3, warnWith: []string{"-test=false"}},
		{name: "flags last true prints flags", args: []string{"-flags=false", "-json", "-flags"}, want: []string{"-flags=false", "-json", "-flags"}, flagEnd: 3, meta: true},
		{name: "tags before separator preserves separator", args: []string{"-tags", "a", "--", "a.cfg"}, want: []string{"--", "a.cfg"}, tags: []string{"a"}, flagEnd: 0},
		{name: "unknown flag", args: []string{"-nosuchflag", "./..."}, want: []string{"-nosuchflag", "./..."}, flagEnd: 1, unknownFlag: true},
		{name: "unknown analyzer dotted flag", args: []string{"-borrow.x", "./..."}, want: []string{"-borrow.x", "./..."}, flagEnd: 1, unknownFlag: true},
	} {
		p, err := parseCommandLine(c.args, testAnalyzers)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if !slices.Equal(p.args, c.want) || !slices.Equal(p.tags, c.tags) ||
			p.flagEnd != c.flagEnd || p.meta != c.meta || p.unknownFlag != c.unknownFlag {
			t.Errorf("%s: args %q tags %q flagEnd %d meta %v unknownFlag %v; want %q %q %d %v %v",
				c.name, p.args, p.tags, p.flagEnd, p.meta, p.unknownFlag,
				c.want, c.tags, c.flagEnd, c.meta, c.unknownFlag)
		}
		if len(p.warnings) != len(c.warnWith) {
			t.Errorf("%s: warnings %q, want %d", c.name, p.warnings, len(c.warnWith))
			continue
		}
		for i, w := range c.warnWith {
			if !strings.Contains(p.warnings[i], w) {
				t.Errorf("%s: warning %q lacks %q", c.name, p.warnings[i], w)
			}
		}
	}
}

func TestParseCommandLineRefusals(t *testing.T) {
	testAnalyzers := pipelineAnalyzerNames()
	for _, args := range [][]string{
		{"-fix", "./..."}, {"--fix", "./..."}, {"-fix=true", "./..."}, {"-diff", "./..."}, {"-fix", "-diff", "./..."},
		{"-tags", "a b", "./..."},
		{"-tags", "a\tb", "./..."},
		{"-tags", "foo\n-toolexec=/bin/true", "./..."},
		{"-tags=foo\nbar", "./..."},
		{"-tags", "foo\r-toolexec=/bin/true", "./..."},
		{"-tags", "foo\vbar", "./..."},
		{"-tags", "foo\fbar", "./..."},
		{"-tags", "foo\u00a0-toolexec=/bin/true", "./..."},
		{"-tags", "foo\u2000bar", "./..."},
		{"-tags", "foo'bar", "./..."},
		{"-tags", `foo"bar`, "./..."},
		{"-tags", "-toolexec=/bin/true", "./..."},
		{"-tags=-toolexec=/bin/true", "./..."},
		{"-tags", " ", "./..."},
		{"-tags", "\n", "./..."},
		{"-tags=foo", "-tags=bar\n-toolexec=/bin/true", "./..."},
		{"-flags", "-tags", "-flags=false", "-flags=false", "./..."},
		{"-flags=false", "-fix", "./..."}, {"--flags=0", "-diff", "./..."}, {"-help=false", "-fix", "./..."},
		{"-flags", "-flags=false", "-fix", "./..."}, {"-flags=true", "-flags=0", "-diff", "./..."},
	} {
		if _, err := parseCommandLine(args, testAnalyzers); err == nil {
			t.Errorf("%q was accepted", args)
		}
	}
}

func TestJSONExit(t *testing.T) {
	for _, c := range []struct {
		name string
		out  string
		want int
	}{
		{"empty", "", pipeline.ExitClean},
		{"no packages", "{}", pipeline.ExitClean},
		{"empty list", `{"p":{"safeunsafe":[]}}`, pipeline.ExitClean},
		{"finding", `{"p":{"safeunsafe":[{"posn":"a:1:1","message":"SAFE001: x"}]}}`, pipeline.ExitFindings},
		{"error", `{"p":{"safeunsafe":{"error":"boom"}}}`, pipeline.ExitFailed},
		{"finding and error", `{"p":{"safeunsafe":[{"posn":"a:1:1","message":"m"}],"borrow":{"error":"boom"}}}`, pipeline.ExitFailed},
		{"not json", "garbage", pipeline.ExitFailed},
	} {
		if got := jsonExit([]byte(c.out)); got != c.want {
			t.Errorf("%s: exit %d, want %d", c.name, got, c.want)
		}
	}
}

func TestDedupJSONUnit(t *testing.T) {
	in := `{
	"m/b": {
		"safeownership": [
			{"posn": "b.go:3:5", "message": "SAFE006: global"}
		]
	},
	"m/b [m/b.test]": {
		"safeownership": [
			{"posn": "b.go:3:5", "message": "SAFE006: global"},
			{"posn": "b_test.go:9:2", "message": "SAFE003: test"}
		],
		"borrow": {"error": "boom"}
	}
}`
	out := string(dedupJSON([]byte(in)))
	if got := strings.Count(out, "SAFE006: global"); got != 1 {
		t.Errorf("SAFE006 count = %d, want 1; out:\n%s", got, out)
	}
	if got := strings.Count(out, "SAFE003: test"); got != 1 {
		t.Errorf("SAFE003 count = %d, want 1; out:\n%s", got, out)
	}
	if !strings.Contains(out, `"error": "boom"`) && !strings.Contains(out, `"error":"boom"`) {
		t.Errorf("analyzer error object lost; out:\n%s", out)
	}
	if code := jsonExit([]byte(out)); code != pipeline.ExitFailed {
		t.Errorf("jsonExit = %d, want %d", code, pipeline.ExitFailed)
	}
}

func TestCoversAllRegisteredAnalyzers(t *testing.T) {
	names := pipelineAnalyzerNames()
	if len(names) == 0 {
		t.Fatal("pipeline.Analyzers() returned no analyzers")
	}
	for _, name := range names {
		desc := strings.TrimSpace(covers[name])
		if desc == "" {
			t.Errorf("covers[%q] is missing or empty", name)
			continue
		}
		p, err := parseCommandLine([]string{"-" + name + "=false", "./..."}, names)
		if err != nil {
			t.Errorf("-%s=false: %v", name, err)
			continue
		}
		if len(p.warnings) != 1 || !strings.Contains(p.warnings[0], desc) {
			t.Errorf("-%s=false: warnings %q, want warning containing %q", name, p.warnings, desc)
		}
	}
}
