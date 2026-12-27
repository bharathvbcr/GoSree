package ci_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// extractTopLevelBlock returns the lines of a top-level YAML block (starting at
// column 0 with "<key>:") up to the next non-indented, non-comment, non-blank line.
func extractTopLevelBlock(t *testing.T, content, key string) string {
	t.Helper()
	lines := strings.Split(content, "\n")
	prefix := key + ":"
	start := -1
	for i, line := range lines {
		if line == prefix || strings.HasPrefix(line, prefix+" ") {
			start = i
			break
		}
	}
	if start == -1 {
		t.Fatalf("top-level YAML key %q not found", key)
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		line := lines[i]
		if line == "" || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "#") {
			continue
		}
		end = i
		break
	}
	return strings.Join(lines[start:end], "\n")
}

// extractJobBlock returns the lines of a job under "jobs:" (indented by 2 spaces).
func extractJobBlock(t *testing.T, content, job string) string {
	t.Helper()
	jobsBlock := extractTopLevelBlock(t, content, "jobs")
	lines := strings.Split(jobsBlock, "\n")
	prefix := "  " + job + ":"
	start := -1
	for i, line := range lines {
		if line == prefix || strings.HasPrefix(line, prefix+" ") {
			start = i
			break
		}
	}
	if start == -1 {
		t.Fatalf("job %q not found under jobs:", job)
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		line := lines[i]
		if line == "" || strings.HasPrefix(line, "   ") || strings.HasPrefix(line, "\t") || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "  -") {
			end = i
			break
		}
	}
	return strings.Join(lines[start:end], "\n")
}

func TestLeadingEdgeWorkflow(t *testing.T) {
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	wfPath := filepath.Join(repo, ".github/workflows/leading-edge.yml")
	wf := readFile(t, wfPath)

	t.Run("concurrency", func(t *testing.T) {
		block := extractTopLevelBlock(t, wf, "concurrency")
		// A scheduled run must have a group of its own, or a manual run cancels it.
		const group = "group: leading-edge-${{ github.ref }}-${{ github.event_name == 'schedule' && github.run_id || format('manual-{0}', inputs.lane) }}\n"
		if !strings.Contains(block, group) {
			t.Errorf("concurrency must have %q, got:\n%s", group, block)
		}
		if !strings.Contains(block, "cancel-in-progress: true") {
			t.Errorf("concurrency must set cancel-in-progress: true, got:\n%s", block)
		}
	})

	t.Run("workflow_dispatch_inputs_and_lane_gating", func(t *testing.T) {
		onBlock := extractTopLevelBlock(t, wf, "on")
		for _, want := range []string{
			"workflow_dispatch:",
			"lane:",
			"type: choice",
			"default: all",
			"- all",
			"- go-rc",
			"- go-tip",
			"- rust",
			"- linux-only",
			"report_issue:",
			"type: boolean",
			"default: false",
		} {
			if !strings.Contains(onBlock, want) {
				t.Errorf("on: block missing %q:\n%s", want, onBlock)
			}
		}

		// Every build/test job must gate on inputs.lane while always running on schedule.
		laneJobs := map[string][]string{
			"resolve-toolchains":     {"github.event_name == 'schedule'", "inputs.lane == 'all'", "inputs.lane == 'go-rc'", "inputs.lane == 'linux-only'"},
			"go-rc":                  {"github.event_name == 'schedule'", "inputs.lane == 'all'", "inputs.lane == 'go-rc'", "inputs.lane == 'linux-only'"},
			"go-rc-musl":             {"github.event_name == 'schedule'", "inputs.lane == 'all'", "inputs.lane == 'go-rc'", "inputs.lane == 'linux-only'"},
			"go-tip":                 {"github.event_name == 'schedule'", "inputs.lane == 'all'", "inputs.lane == 'go-tip'", "inputs.lane == 'linux-only'"},
			"go-tip-musl":            {"github.event_name == 'schedule'", "inputs.lane == 'all'", "inputs.lane == 'go-tip'", "inputs.lane == 'linux-only'"},
			"x-tools":                {"github.event_name == 'schedule'", "inputs.lane == 'all'", "inputs.lane == 'linux-only'"},
			"rust-leading-edge":      {"github.event_name == 'schedule'", "inputs.lane == 'all'", "inputs.lane == 'rust'", "inputs.lane == 'linux-only'"},
			"rust-leading-edge-musl": {"github.event_name == 'schedule'", "inputs.lane == 'all'", "inputs.lane == 'rust'", "inputs.lane == 'linux-only'"},
			"cgo-disabled":           {"github.event_name == 'schedule'", "inputs.lane == 'all'", "inputs.lane == 'linux-only'"},
		}
		for job, checks := range laneJobs {
			jb := extractJobBlock(t, wf, job)
			for _, want := range checks {
				if !strings.Contains(jb, want) {
					t.Errorf("job %s missing lane gate %q", job, want)
				}
			}
		}

		// Matrix jobs that include macos-latest must exclude macos-latest for linux-only dispatches.
		for _, job := range []string{"go-rc", "go-tip", "rust-leading-edge"} {
			jb := extractJobBlock(t, wf, job)
			if !strings.Contains(jb, "fromJSON(") || !strings.Contains(jb, "inputs.lane == 'linux-only'") {
				t.Errorf("job %s must filter macos-latest out of matrix.os when inputs.lane == 'linux-only'", job)
			}
			if !strings.Contains(jb, "macos-latest") {
				t.Errorf("job %s must preserve macos-latest for scheduled and full runs", job)
			}
		}
	})

	t.Run("shared_rc_resolver", func(t *testing.T) {
		resolveJob := extractJobBlock(t, wf, "resolve-toolchains")
		for _, want := range []string{
			"runs-on: ubuntu-latest",
			"go_rc_version:",
			"go_rc_linux_amd64_file:",
			"go_rc_linux_amd64_sha256:",
			"tools/ci/resolve_go_rc.py",
		} {
			if !strings.Contains(resolveJob, want) {
				t.Errorf("resolve-toolchains job missing %q", want)
			}
		}

		goRCJob := extractJobBlock(t, wf, "go-rc")
		if !strings.Contains(goRCJob, "needs: [resolve-toolchains]") && !strings.Contains(goRCJob, "needs: resolve-toolchains") {
			t.Errorf("go-rc job must depend on resolve-toolchains")
		}
		if !strings.Contains(goRCJob, "needs.resolve-toolchains.outputs.go_rc_version") {
			t.Errorf("go-rc job must consume needs.resolve-toolchains.outputs.go_rc_version")
		}

		goRCMuslJob := extractJobBlock(t, wf, "go-rc-musl")
		if !strings.Contains(goRCMuslJob, "needs: [resolve-toolchains]") && !strings.Contains(goRCMuslJob, "needs: resolve-toolchains") {
			t.Errorf("go-rc-musl job must depend on resolve-toolchains")
		}
		for _, want := range []string{
			"needs.resolve-toolchains.outputs.go_rc_linux_amd64_file",
			"needs.resolve-toolchains.outputs.go_rc_linux_amd64_sha256",
			"sha256sum -c -",
		} {
			if !strings.Contains(goRCMuslJob, want) {
				t.Errorf("go-rc-musl job missing %q", want)
			}
		}
		if strings.Contains(goRCMuslJob, "https://go.dev/dl/?mode=json") {
			t.Errorf("go-rc-musl must not re-query go.dev/dl JSON feed directly")
		}

		hardcodedRC := regexp.MustCompile(`\d+\.\d+(?:\.\d+)?-rc\.\d+`)
		if match := hardcodedRC.FindString(wf); match != "" {
			t.Errorf("leading-edge.yml must not hardcode RC version %q", match)
		}
	})

	t.Run("report_job_gating_and_step_awareness", func(t *testing.T) {
		topPerms := extractTopLevelBlock(t, wf, "permissions")
		if !strings.Contains(topPerms, "contents: read") {
			t.Errorf("top-level permissions must retain contents: read")
		}
		if strings.Contains(topPerms, "actions:") || strings.Contains(topPerms, "issues:") {
			t.Errorf("top-level permissions must not grant actions or issues:\n%s", topPerms)
		}

		reportJob := extractJobBlock(t, wf, "report")
		for _, want := range []string{
			"resolve-toolchains",
			"github.ref == 'refs/heads/main'",
			"github.event_name == 'schedule' || inputs.report_issue == true",
			"actions: read",
			"issues: write",
			"listJobsForWorkflowRun",
			"started_at",
			"context.eventName === 'schedule'",
			"never_started: 'Never started'",
			"context.eventName",
		} {
			if !strings.Contains(reportJob, want) {
				t.Errorf("report job missing %q", want)
			}
		}
		if strings.Contains(reportJob, "'The scheduled leading-edge CI workflow failed or timed out on `main`.'") {
			t.Errorf("report job must not unconditionally hardcode scheduled workflow text")
		}
	})

	t.Run("resolver_script_rc_selection_and_stable_fallback", func(t *testing.T) {
		python, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("python3 not available")
		}
		script := filepath.Join(repo, "tools/ci/resolve_go_rc.py")
		if _, err := os.Stat(script); err != nil {
			t.Fatalf("resolver script missing at %s: %v", script, err)
		}

		shaA := strings.Repeat("a", 64)
		shaB := strings.Repeat("b", 64)
		shaC := strings.Repeat("c", 64)

		cases := []struct {
			name        string
			feed        string
			wantErr     bool
			wantVersion string
			wantFile    string
			wantSHA     string
		}{
			{
				name: "selects_upcoming_rc_over_stable",
				feed: `[
					{"version":"go1.28rc1","stable":false,"files":[
						{"filename":"go1.28rc1.darwin-arm64.tar.gz","os":"darwin","arch":"arm64","kind":"archive","sha256":"` + shaC + `"},
						{"filename":"go1.28rc1.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + shaA + `"}
					]},
					{"version":"go1.27.5","stable":true,"files":[
						{"filename":"go1.27.5.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + shaB + `"}
					]}
				]`,
				wantVersion: "1.28.0-rc.1",
				wantFile:    "go1.28rc1.linux-amd64.tar.gz",
				wantSHA:     shaA,
			},
			{
				name: "selects_highest_rc_among_multiple",
				feed: `[
					{"version":"go1.28rc1","stable":false,"files":[
						{"filename":"go1.28rc1.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + shaA + `"}
					]},
					{"version":"go1.28rc2","stable":false,"files":[
						{"filename":"go1.28rc2.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + shaB + `"}
					]},
					{"version":"go1.27.5","stable":true,"files":[
						{"filename":"go1.27.5.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + shaC + `"}
					]}
				]`,
				wantVersion: "1.28.0-rc.2",
				wantFile:    "go1.28rc2.linux-amd64.tar.gz",
				wantSHA:     shaB,
			},
			{
				name: "falls_back_to_latest_stable_when_no_rc",
				feed: `[
					{"version":"go1.27.5","stable":true,"files":[
						{"filename":"go1.27.5.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + shaB + `"}
					]},
					{"version":"go1.27.4","stable":true,"files":[
						{"filename":"go1.27.4.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + shaC + `"}
					]}
				]`,
				wantVersion: "1.27.5",
				wantFile:    "go1.27.5.linux-amd64.tar.gz",
				wantSHA:     shaB,
			},
			{
				name: "falls_back_to_stable_when_only_older_rc_exists",
				feed: `[
					{"version":"go1.28.0","stable":true,"files":[
						{"filename":"go1.28.0.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + shaB + `"}
					]},
					{"version":"go1.28rc2","stable":false,"files":[
						{"filename":"go1.28rc2.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + shaA + `"}
					]}
				]`,
				wantVersion: "1.28.0",
				wantFile:    "go1.28.0.linux-amd64.tar.gz",
				wantSHA:     shaB,
			},
			{
				name: "fails_closed_on_invalid_sha256",
				feed: `[
					{"version":"go1.28rc1","stable":false,"files":[
						{"filename":"go1.28rc1.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"not-a-sha256"}
					]}
				]`,
				wantErr: true,
			},
			{
				name: "fails_closed_on_missing_linux_amd64_archive",
				feed: `[
					{"version":"go1.28rc1","stable":false,"files":[
						{"filename":"go1.28rc1.darwin-arm64.tar.gz","os":"darwin","arch":"arm64","kind":"archive","sha256":"` + shaA + `"}
					]}
				]`,
				wantErr: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				feedFile := filepath.Join(t.TempDir(), "dl.json")
				if err := os.WriteFile(feedFile, []byte(tc.feed), 0o644); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(python, script, "--input", feedFile)
				out, err := cmd.CombinedOutput()
				if tc.wantErr {
					if err == nil {
						t.Fatalf("expected error, got exit 0:\n%s", out)
					}
					return
				}
				if err != nil {
					t.Fatalf("resolve_go_rc.py failed: %v\n%s", err, out)
				}
				got := map[string]string{}
				for line := range strings.Lines(string(out)) {
					line = strings.TrimSpace(line)
					if k, v, ok := strings.Cut(line, "="); ok {
						got[k] = v
					}
				}
				if got["go_rc_version"] != tc.wantVersion {
					t.Errorf("go_rc_version = %q, want %q", got["go_rc_version"], tc.wantVersion)
				}
				if got["go_rc_linux_amd64_file"] != tc.wantFile {
					t.Errorf("go_rc_linux_amd64_file = %q, want %q", got["go_rc_linux_amd64_file"], tc.wantFile)
				}
				if got["go_rc_linux_amd64_sha256"] != tc.wantSHA {
					t.Errorf("go_rc_linux_amd64_sha256 = %q, want %q", got["go_rc_linux_amd64_sha256"], tc.wantSHA)
				}
			})
		}
	})
}
