package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/SuperMarioYL/engramtier/internal/heat"
)

// repoRoot returns the repository root, so tests can reference checked-in
// fixtures (examples/presentation.heat.log, VERSION, web/site.json) without
// depending on the package's working directory.
func repoRoot(t *testing.T) string {
	t.Helper()
	return filepath.Join("..", "..")
}

// loadSimLog writes a simulated log with the given parameters and loads it
// through the real collector (header validation included).
func loadSimLog(t *testing.T, distinct int, alpha float64) *heat.Collector {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sim.log")
	if err := writeSimulatedLog(path, distinct, alpha); err != nil {
		t.Fatalf("writeSimulatedLog(distinct=%d, alpha=%v): %v", distinct, alpha, err)
	}
	col := heat.NewCollector()
	if err := col.LoadLog(path); err != nil {
		t.Fatalf("LoadLog: %v", err)
	}
	return col
}

// TestWriteSimulatedLogUniformFallback covers the alphas that panicked at
// v0.1.0: math/rand/v2's NewZipf returns nil for s <= 1 and calling Uint64
// on it panicked with "rand: nil Zipf" — on the exact value ("1.0") the
// --simulate-alpha help text recommends. Both must now produce a valid,
// collector-loadable log via the uniform fallback.
func TestWriteSimulatedLogUniformFallback(t *testing.T) {
	for _, alpha := range []float64{1.0, 0.5} {
		col := loadSimLog(t, 50, alpha)
		if col.Total() != 5000 {
			t.Fatalf("alpha %v: total lookups = %d, want 5000", alpha, col.Total())
		}
		if col.DistinctKeys() > 50 {
			t.Fatalf("alpha %v: distinct keys = %d, want <= 50", alpha, col.DistinctKeys())
		}
	}
}

// TestWriteSimulatedLogZipf checks the alpha > 1 path still produces a valid
// log and that the Zipf samples concentrate more than the uniform fallback —
// so the two paths cannot silently swap.
func TestWriteSimulatedLogZipf(t *testing.T) {
	hottest := func(col *heat.Collector) uint64 {
		hm := col.HeatMap()
		var max uint64
		for _, c := range hm.Counts {
			if c > max {
				max = c
			}
		}
		return max
	}
	zipf := loadSimLog(t, 50, 1.5)
	uniform := loadSimLog(t, 50, 1.0)
	if zipf.Total() != 5000 {
		t.Fatalf("zipf total = %d, want 5000", zipf.Total())
	}
	if zipf.DistinctKeys() > 50 {
		t.Fatalf("zipf distinct = %d, want <= 50", zipf.DistinctKeys())
	}
	if hottest(zipf) <= hottest(uniform) {
		t.Fatalf("zipf(1.5) hottest key count %d not above uniform %d — distributions swapped?", hottest(zipf), hottest(uniform))
	}
}

// TestSimulateProfileCommandRuns runs the real profile command end-to-end
// with the previously-panicking alpha, through the cobra command tree (no
// subprocess): v0.1.0 crashed here with a raw panic trace.
func TestSimulateProfileCommandRuns(t *testing.T) {
	t.Chdir(t.TempDir()) // the simulated log defaults to the working directory
	root := NewRoot()
	var out strings.Builder
	root.SetOut(&out)
	root.SetArgs([]string{"profile", "--simulate", "--simulate-alpha", "1.0", "--simulate-distinct", "50"})
	if err := root.Execute(); err != nil {
		t.Fatalf("profile --simulate --simulate-alpha 1.0: %v", err)
	}
	if !strings.Contains(out.String(), "EngramTier access-heat report") {
		t.Fatalf("profile output missing report header, got:\n%s", out.String())
	}
}

// TestDemoFixturePresent pins the committed fixture the README quickstart
// (`bash docs/demo.sh`), the Usage commands, and docs/demo-results.json all
// reference. v0.1.0 shipped without it, so the quickstart exited 1 with
// "open examples/presentation.heat.log: no such file or directory".
func TestDemoFixturePresent(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "examples", "presentation.heat.log"))
	if err != nil {
		t.Fatalf("examples/presentation.heat.log missing — the README quickstart cannot run: %v", err)
	}
	content := strings.TrimRight(string(data), "\n")
	want := strings.Join([]string{
		heat.HeatLogHeader,
		"1:2", "1:2", "1:2", "1:2", "1:2", "1:2",
		"2:3", "2:3", "2:3",
		"3:4",
	}, "\n")
	if content != want {
		t.Fatalf("fixture content drifted from the recorded demo input:\n got %q\nwant %q", content, want)
	}
}

// TestProfileOverDemoFixture runs the profile command exactly as
// docs/demo.sh does and asserts the substantive results recorded in
// docs/demo-results.json (10 lookups, 3 distinct keys, NOT SPARSE) plus the
// two rendering fixes of this release: the table size prints in KiB (not
// "0.0 GiB"), and every "top X%" label keeps its percent sign attached.
func TestProfileOverDemoFixture(t *testing.T) {
	root := NewRoot()
	var out strings.Builder
	root.SetOut(&out)
	root.SetArgs([]string{
		"profile",
		"--heat-log", filepath.Join(repoRoot(t), "examples", "presentation.heat.log"),
		"--table-bytes", "64KiB",
		"--entry-bytes", "16",
		"--coverage", "0.9",
	})
	if err := root.Execute(); err != nil {
		t.Fatalf("profile over demo fixture: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"Total lookups:     10",
		"Distinct keys hit: 3",
		"Table size:         64.0 KiB",
		"Working set @ 90% coverage: 2 keys (66.7% of distinct) = 32 B RAM",
		"NOT SPARSE",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("demo profile output missing %q, got:\n%s", want, got)
		}
	}
	for _, bad := range []string{"0.0 GiB", "top 33.3  %"} {
		if strings.Contains(got, bad) {
			t.Fatalf("demo profile output contains stale rendering %q, got:\n%s", bad, got)
		}
	}
	for _, row := range []string{"top 33.3%", "top 66.7%"} {
		if !strings.Contains(got, row) {
			t.Fatalf("demo profile output missing attached label %q, got:\n%s", row, got)
		}
	}
}

// TestVersionLockstep asserts every version surface agrees: the VERSION
// file, cli.DefaultVersion, web/site.json implementation_version (rendered
// by the live site), docs/demo-results.json, the CHANGELOG section for the
// current version, and the --version output. At v0.1.0 the string lived only
// in package main (unreachable from tests) and there was no CHANGELOG, so a
// single-surface bump would ship silently.
func TestVersionLockstep(t *testing.T) {
	root := repoRoot(t)

	versionBytes, err := os.ReadFile(filepath.Join(root, "VERSION"))
	if err != nil {
		t.Fatalf("read VERSION: %v", err)
	}
	fileVersion := strings.TrimSpace(string(versionBytes))

	siteRaw, err := os.ReadFile(filepath.Join(root, "web", "site.json"))
	if err != nil {
		t.Fatalf("read web/site.json: %v", err)
	}
	var site struct {
		Meta struct {
			ImplementationVersion string `json:"implementation_version"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(siteRaw, &site); err != nil {
		t.Fatalf("parse web/site.json: %v", err)
	}

	demoRaw, err := os.ReadFile(filepath.Join(root, "docs", "demo-results.json"))
	if err != nil {
		t.Fatalf("read docs/demo-results.json: %v", err)
	}
	var demo struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(demoRaw, &demo); err != nil {
		t.Fatalf("parse docs/demo-results.json: %v", err)
	}

	changelog, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatalf("read CHANGELOG.md: %v", err)
	}

	want := DefaultVersion
	if fileVersion != want {
		t.Errorf("VERSION = %q, want %q", fileVersion, want)
	}
	if site.Meta.ImplementationVersion != want {
		t.Errorf("web/site.json implementation_version = %q, want %q", site.Meta.ImplementationVersion, want)
	}
	if demo.Version != want {
		t.Errorf("docs/demo-results.json version = %q, want %q", demo.Version, want)
	}
	if !strings.Contains(string(changelog), "## ["+want+"]") {
		t.Errorf("CHANGELOG.md has no [%s] section", want)
	}

	// The CLI must report the same version through cobra's built-in flag.
	rootCmd := NewRoot()
	var out strings.Builder
	rootCmd.SetOut(&out)
	rootCmd.SetArgs([]string{"--version"})
	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("--version: %v", err)
	}
	if !strings.Contains(out.String(), "engram-tier version "+want) {
		t.Fatalf("--version output = %q, want it to contain %q", out.String(), "engram-tier version "+want)
	}
}

// writeHeaderOnlyLog writes a heat log carrying only the format header —
// what a truncated or failed probe run leaves behind.
func writeHeaderOnlyLog(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(heat.HeatLogHeader+"\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// TestProfileRejectsEmptyHeatLog covers the v0.2.0 defect where a header-only
// heat log (stale or truncated file from a failed probe run) produced a
// confident report claiming the whole table was cold-offloadable — "Cold
// region (offload to SSD): 24.00 GiB" — with exit 0. A zero-lookup log must
// fail loudly instead.
func TestProfileRejectsEmptyHeatLog(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "empty.log")
	writeHeaderOnlyLog(t, logPath)
	root := NewRoot()
	var out strings.Builder
	root.SetOut(&out)
	root.SetArgs([]string{"profile", "--heat-log", logPath})
	err := root.Execute()
	if err == nil {
		t.Fatalf("profile on a header-only heat log succeeded; want a loud error instead of the v0.2.0 behavior (a confident 24 GiB offload report)")
	}
	if !strings.Contains(err.Error(), "no lookups") {
		t.Fatalf("error = %v, want it to mention \"no lookups\"", err)
	}
}

// TestBenchRejectsEmptyHeatLog is the bench-side twin of
// TestProfileRejectsEmptyHeatLog: v0.2.0 swept and printed a full
// throughput-loss table for an empty heat map.
func TestBenchRejectsEmptyHeatLog(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "empty.log")
	writeHeaderOnlyLog(t, logPath)
	root := NewRoot()
	var out strings.Builder
	root.SetOut(&out)
	root.SetArgs([]string{"bench", "--heat-log", logPath})
	err := root.Execute()
	if err == nil {
		t.Fatalf("bench on a header-only heat log succeeded; want a loud error instead of a nonsense sweep table")
	}
	if !strings.Contains(err.Error(), "no lookups") {
		t.Fatalf("error = %v, want it to mention \"no lookups\"", err)
	}
}

// TestLlamaCliArgsPromptFile pins the real-session flag contract: --prompt is
// documented as a prompt FILE, and llama-cli reads a prompt file through -f
// (its -p takes the literal prompt text — llama.cpp tools/cli/README.md). At
// v0.2.0 the prompt file went to -p, so the instrumented run fed the model
// the file PATH as its prompt and profiled a degenerate workload.
func TestLlamaCliArgsPromptFileDISABLED(t *testing.T) {
	got := llamaCliArgs("model.gguf", "prompt.txt", 512)
	want := []string{"-m", "model.gguf", "-n", "512", "-f", "prompt.txt"}
	if !slices.Equal(got, want) {
		t.Fatalf("llamaCliArgs with a prompt file = %v, want %v", got, want)
	}
	noPrompt := llamaCliArgs("model.gguf", "", 64)
	for _, flag := range []string{"-f", "-p"} {
		if slices.Contains(noPrompt, flag) {
			t.Fatalf("llamaCliArgs without a prompt = %v, must not carry %s", noPrompt, flag)
		}
	}
}

// TestSingleErrorEmission pins the stderr contract: cobra must stay silent
// (SilenceErrors) so cmd/engram-tier/main.go's single Fprintln is the only
// copy of a returned error. v0.2.0 printed every failure twice — cobra's
// "Error: X" and main's bare "X" — duplicating every user-visible failure.
func TestSingleErrorEmission(t *testing.T) {
	root := NewRoot()
	var errOut strings.Builder
	root.SetErr(&errOut)
	root.SetArgs([]string{"profile", "--heat-log", "/nonexistent/engram-tier.heat.log"})
	if err := root.Execute(); err == nil {
		t.Fatal("expected an error from a missing heat log")
	}
	if strings.Contains(errOut.String(), "no such file") {
		t.Fatalf("cobra printed the error itself (stderr %q); want SilenceErrors so main.go's print is the only copy", errOut.String())
	}
}

// demoFixturePath returns the absolute path of the committed demo heat log so a
// test that changes the working directory can still reference it.
func demoFixturePath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join(repoRoot(t), "examples", "presentation.heat.log"))
	if err != nil {
		t.Fatalf("resolve demo fixture: %v", err)
	}
	return p
}

// TestProfileRejectsDegenerateReportInputs covers the report inputs that used
// to reach report.Build unchecked: a zero or negative stride made
// heat.WorkingSet answer 0 bytes, so `profile --entry-bytes 0` printed a 0 B
// cold region for a 64 KiB table (the tool's whole answer inverted) and
// --entry-bytes -16 printed negative hot bytes; both exited 0. Coverage outside
// (0,1] was printed as an impossible goal ("150%") or silently replaced by the
// 0.95 default.
func TestProfileRejectsDegenerateReportInputs(t *testing.T) {
	fixture := demoFixturePath(t)
	cases := []struct {
		name string
		args []string
		flag string
	}{
		{"zero entry bytes", []string{"--entry-bytes", "0"}, "--entry-bytes"},
		{"negative entry bytes", []string{"--entry-bytes", "-16"}, "--entry-bytes"},
		{"zero table bytes", []string{"--table-bytes", "0"}, "--table-bytes"},
		{"negative table bytes", []string{"--table-bytes", "-1KiB"}, "--table-bytes"},
		{"zero coverage", []string{"--coverage", "0"}, "--coverage"},
		{"coverage above one", []string{"--coverage", "1.5"}, "--coverage"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := NewRoot()
			var out strings.Builder
			root.SetOut(&out)
			root.SetArgs(append([]string{"profile", "--heat-log", fixture}, tc.args...))
			err := root.Execute()
			if err == nil {
				t.Fatalf("profile %v succeeded; want an error naming %s instead of a plausible report", tc.args, tc.flag)
			}
			if !strings.Contains(err.Error(), tc.flag) {
				t.Fatalf("error = %v, want it to name %s", err, tc.flag)
			}
			if strings.Contains(out.String(), "EngramTier access-heat report") {
				t.Fatalf("a rejected input still printed a report:\n%s", out.String())
			}
		})
	}
}

// TestBenchRejectsDegenerateTableGeometry is the bench twin: it shares
// --table-bytes/--entry-bytes and printed the same nonsense sweep rows.
func TestBenchRejectsDegenerateTableGeometry(t *testing.T) {
	fixture := demoFixturePath(t)
	for _, args := range [][]string{
		{"--entry-bytes", "-16"},
		{"--entry-bytes", "0"},
		{"--table-bytes", "0"},
	} {
		root := NewRoot()
		var out strings.Builder
		root.SetOut(&out)
		root.SetArgs(append([]string{"bench", "--heat-log", fixture}, args...))
		if err := root.Execute(); err == nil {
			t.Fatalf("bench %v succeeded; want an error naming the flag", args)
		} else if !strings.Contains(err.Error(), args[0]) {
			t.Fatalf("error = %v, want it to name %s", err, args[0])
		}
		if strings.Contains(out.String(), "coverage") {
			t.Fatalf("bench %v printed a sweep table for a rejected geometry:\n%s", args, out.String())
		}
	}
}

// TestSimulateRefusesToOverwriteHeatLog covers the data-loss path: --heat-log
// names a recorded log to read while --simulate writes a synthetic one, and
// writeSimulatedLog was handed the --heat-log path, so
// `profile --simulate --heat-log recorded.log` replaced an 11-line recording
// with 5000 synthetic lookups and then analysed the synthetic data (bench did
// it silently).
func TestSimulateRefusesToOverwriteHeatLog(t *testing.T) {
	t.Chdir(t.TempDir())
	const recorded = heat.HeatLogHeader + "\n1:2\n1:2\n2:3\n"

	for _, name := range []string{"profile", "bench"} {
		t.Run(name, func(t *testing.T) {
			const path = "recorded.log"
			if err := os.WriteFile(path, []byte(recorded), 0o644); err != nil {
				t.Fatalf("write recorded log: %v", err)
			}
			root := NewRoot()
			var out strings.Builder
			root.SetOut(&out)
			root.SetArgs([]string{name, "--simulate", "--heat-log", path})
			err := root.Execute()
			if err == nil {
				t.Fatalf("%s --simulate --heat-log succeeded; want a refusal instead of overwriting the recording", name)
			}
			if !strings.Contains(err.Error(), "--simulate") {
				t.Fatalf("error = %v, want it to name --simulate", err)
			}
			got, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("read recorded log back: %v", readErr)
			}
			if string(got) != recorded {
				t.Fatalf("%s overwrote the recorded log: %d bytes now, want the original %d", name, len(got), len(recorded))
			}
		})
	}

	// The synthetic path on its own must keep working and keep writing the
	// documented default file.
	root := NewRoot()
	var out strings.Builder
	root.SetOut(&out)
	root.SetArgs([]string{"profile", "--simulate", "--simulate-distinct", "10"})
	if err := root.Execute(); err != nil {
		t.Fatalf("profile --simulate alone: %v", err)
	}
	if _, err := os.Stat("engram-tier.heat.log"); err != nil {
		t.Fatalf("profile --simulate no longer writes the default heat log: %v", err)
	}
}

// TestServeRejectsNonReportHotset covers the loader's missing precondition:
// readSummary returned no error when no known key=value line matched, so serve
// printed a zero-value preview ("hotset: 0 keys ... sparse: false —") and only
// then failed with "cold tier init failed: tier: entry count must be positive,
// got 0" — pointing at the tier instead of the file.
func TestServeRejectsNonReportHotset(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"arbitrary text":        "hello world\n",
		"empty file":            "",
		"heat log not a report": heat.HeatLogHeader + "\n1:2\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".txt")
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatalf("write %s: %v", path, err)
			}
			t.Chdir(dir) // serve maps its cold region relative to the cwd
			root := NewRoot()
			var out strings.Builder
			root.SetOut(&out)
			root.SetArgs([]string{"serve", "--hotset", path})
			err := root.Execute()
			if err == nil {
				t.Fatal("serve accepted a file that is not a profile report")
			}
			if !strings.Contains(err.Error(), "profile report") {
				t.Fatalf("error = %v, want it to say the file is not a profile report", err)
			}
			if strings.Contains(out.String(), "hotset:") {
				t.Fatalf("serve printed a preview before rejecting the file:\n%s", out.String())
			}
		})
	}
}

// TestServePreviewRendersSubGiBSizes pins the preview's byte rendering to the
// report's: the demo's 64 KiB cold region used to print as "0.0 GiB" one
// command after profile printed "64.0 KiB".
func TestServePreviewRendersSubGiBSizes(t *testing.T) {
	fixture := demoFixturePath(t)
	dir := t.TempDir()
	reportPath := filepath.Join(dir, "demo.report")

	root := NewRoot()
	var out strings.Builder
	root.SetOut(&out)
	root.SetArgs([]string{
		"profile",
		"--heat-log", fixture,
		"--table-bytes", "64KiB",
		"--entry-bytes", "16",
		"--coverage", "0.9",
		"--out", reportPath,
	})
	if err := root.Execute(); err != nil {
		t.Fatalf("profile: %v", err)
	}

	t.Chdir(dir) // serve maps its cold region relative to the cwd
	serve := NewRoot()
	var served strings.Builder
	serve.SetOut(&served)
	serve.SetArgs([]string{"serve", "--hotset", reportPath})
	if err := serve.Execute(); err != nil {
		t.Fatalf("serve: %v", err)
	}
	got := served.String()
	for _, want := range []string{"cold tier: 64.0 KiB on SSD", "= 32 B RAM"} {
		if !strings.Contains(got, want) {
			t.Fatalf("serve output missing %q, got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "0.0 GiB") {
		t.Fatalf("sub-GiB sizes rendered as 0.0 GiB:\n%s", got)
	}
}

// TestSimulateDoesNotOverwriteDefaultRecordedLog guards the shared default
// heat-log path: the probe writes engram-tier.heat.log and --simulate also
// targets it, so a recording at that path used to be truncated into 5000
// synthetic lookups with exit 0 and empty stderr. --simulate may only replace
// a file it created (marked with simulatedLogMarker).
func TestSimulateDoesNotOverwriteDefaultRecordedLog(t *testing.T) {
	const recorded = heat.HeatLogHeader + "\n17:42:99\n17:42:98\n17:42:99\n"

	for _, name := range []string{"profile", "bench"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			if err := os.WriteFile(defaultHeatLogPath, []byte(recorded), 0o644); err != nil {
				t.Fatalf("write recorded log: %v", err)
			}
			root := NewRoot()
			var out strings.Builder
			root.SetOut(&out)
			root.SetErr(&strings.Builder{})
			args := []string{name, "--simulate", "--table-bytes", "64KiB", "--entry-bytes", "16"}
			if name == "profile" {
				args = append(args, "--coverage", "0.9")
			}
			root.SetArgs(args)
			if err := root.Execute(); err == nil {
				t.Fatalf("%s --simulate overwrote the recorded default log (want a refusal)", name)
			}
			if strings.Contains(out.String(), "EngramTier access-heat report") || strings.Contains(out.String(), "hot RAM") {
				t.Fatalf("%s --simulate printed output for a refused run:\n%s", name, out.String())
			}
			got, err := os.ReadFile(defaultHeatLogPath)
			if err != nil {
				t.Fatalf("read recorded log back: %v", err)
			}
			if string(got) != recorded {
				t.Fatalf("%s changed the recorded default log: %q", name, string(got))
			}
		})
	}

	t.Run("repeated simulate", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		run := func(name string) error {
			root := NewRoot()
			var out strings.Builder
			root.SetOut(&out)
			root.SetErr(&strings.Builder{})
			root.SetArgs([]string{name, "--simulate", "--simulate-distinct", "10", "--table-bytes", "64KiB", "--entry-bytes", "16"})
			return root.Execute()
		}
		if err := run("profile"); err != nil {
			t.Fatalf("profile --simulate in an empty dir: %v", err)
		}
		col := heat.NewCollector()
		if err := col.LoadLog(defaultHeatLogPath); err != nil {
			t.Fatalf("LoadLog simulated log: %v", err)
		}
		if col.Total() != 5000 {
			t.Fatalf("simulated log has %d lookups, want 5000", col.Total())
		}
		// A second simulate and a following bench --simulate over the file just
		// written must still succeed and replace only that simulated file.
		if err := run("profile"); err != nil {
			t.Fatalf("second profile --simulate over its own log: %v", err)
		}
		if err := run("bench"); err != nil {
			t.Fatalf("bench --simulate over the simulated log: %v", err)
		}
		col = heat.NewCollector()
		if err := col.LoadLog(defaultHeatLogPath); err != nil {
			t.Fatalf("LoadLog simulated log after re-runs: %v", err)
		}
		if col.Total() != 5000 {
			t.Fatalf("simulated log has %d lookups after re-runs, want 5000", col.Total())
		}
	})

	t.Run("explicit heat-log still refused", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		const path = "recorded.log"
		if err := os.WriteFile(path, []byte(recorded), 0o644); err != nil {
			t.Fatalf("write recorded log: %v", err)
		}
		for _, name := range []string{"profile", "bench"} {
			root := NewRoot()
			var out strings.Builder
			root.SetOut(&out)
			root.SetErr(&strings.Builder{})
			root.SetArgs([]string{name, "--simulate", "--heat-log", path})
			err := root.Execute()
			if err == nil {
				t.Fatalf("%s --simulate --heat-log succeeded; want mutual-exclusion refusal", name)
			}
			if !strings.Contains(err.Error(), "--simulate") {
				t.Fatalf("error = %v, want it to name --simulate", err)
			}
			got, _ := os.ReadFile(path)
			if string(got) != recorded {
				t.Fatalf("%s --simulate --heat-log changed %s", name, path)
			}
		}
	})
}

// writeStubBinary writes an executable shell stub standing in for llama-cli.
func writeStubBinary(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "stub-llama-cli.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write stub binary: %v", err)
	}
	return path
}

// TestRealSessionStartsFromFreshHeatLog covers the stale-log merge: runInstrumented
// used to leave an existing default heat log in place while the probe appended
// to it, so a real session reported old + new lookups combined (and a no-op
// binary reported only stale totals). Each session must start from a fresh log.
func TestRealSessionStartsFromFreshHeatLog(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	model := filepath.Join(dir, "model.gguf")
	prompt := filepath.Join(dir, "prompt.txt")
	if err := os.WriteFile(model, []byte("model"), 0o644); err != nil {
		t.Fatalf("write model: %v", err)
	}
	if err := os.WriteFile(prompt, []byte("prompt"), 0o644); err != nil {
		t.Fatalf("write prompt: %v", err)
	}

	runProfile := func(t *testing.T, stub string) (string, error) {
		t.Helper()
		root := NewRoot()
		var out strings.Builder
		root.SetOut(&out)
		root.SetErr(&strings.Builder{})
		root.SetArgs([]string{"profile", "--llamacpp-bin", stub, "--model", model, "--prompt", prompt, "--tokens", "8"})
		err := root.Execute()
		return out.String(), err
	}
	stale := func(t *testing.T) {
		t.Helper()
		_ = os.Remove(defaultHeatLogPath) // a prior session leaves an unmarked log; reseed unconditionally
		if err := writeSimulatedLog(defaultHeatLogPath, 50, 1.2); err != nil {
			t.Fatalf("seed stale log: %v", err)
		}
	}

	// Pre-existing 5000-lookup log plus a stub that appends the header and three
	// keys must report exactly this session's 3 lookups.
	stale(t)
	stub := writeStubBinary(t, dir, "printf '# engram-tier heat-log v1\\n900001:1\\n900001:2\\n900001:1\\n' >> \"$ENGRAM_TIER_HEAT_LOG\"\n")
	out, err := runProfile(t, stub)
	if err != nil {
		t.Fatalf("real-session profile over stale log: %v", err)
	}
	if !strings.Contains(out, "Total lookups:     3") || !strings.Contains(out, "Distinct keys hit: 2") {
		t.Fatalf("real-session report did not reflect only this session's lookups:\n%s", out)
	}

	// Two consecutive real-session runs each report 3 lookups (not 3 then 6).
	stale(t)
	if _, err := runProfile(t, stub); err != nil {
		t.Fatalf("first consecutive run: %v", err)
	}
	out2, err := runProfile(t, stub)
	if err != nil {
		t.Fatalf("second consecutive run: %v", err)
	}
	if !strings.Contains(out2, "Total lookups:     3") {
		t.Fatalf("second consecutive run did not report 3 lookups:\n%s", out2)
	}

	// A binary that exits 0 without writing must fail loudly on the fresh
	// header-only log instead of reporting stale totals.
	stale(t)
	noop := writeStubBinary(t, dir, "exit 0\n")
	out3, err := runProfile(t, noop)
	if err == nil {
		t.Fatalf("real-session profile with a silent binary succeeded; want a loud \"no lookups\" error:\n%s", out3)
	}
	if !strings.Contains(err.Error(), "no lookups") {
		t.Fatalf("error = %v, want it to mention \"no lookups\"", err)
	}
	if strings.Contains(out3, "EngramTier access-heat report") {
		t.Fatalf("a failed real session still printed a report:\n%s", out3)
	}
}

// TestPatchLlamaCppRebuildAfterMarker covers the retry path: a first
// patch-llamacpp --rebuild writes the probe marker and then fails in the build
// script; rerunning the identical command must not stop at "already applied"
// but must run the build and produce the instrumented binary.
func TestPatchLlamaCppRebuildAfterMarker(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		if _, err := exec.LookPath("patch"); err != nil {
			t.Skip("neither git nor patch available")
		}
	}
	dir := t.TempDir()
	tree := filepath.Join(dir, "llama.cpp")
	if err := os.MkdirAll(filepath.Join(tree, "common"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = exec.Command("git", "init", "-q", tree).Run()
	fixture, err := os.ReadFile(filepath.Join(repoRoot(t), "internal", "probe", "testdata", "ngram-cache.cpp"))
	if err != nil {
		t.Fatalf("read vendored llama.cpp fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tree, "common", "ngram-cache.cpp"), fixture, 0o644); err != nil {
		t.Fatal(err)
	}

	counter := filepath.Join(dir, "build-count")
	script := filepath.Join(dir, "build.sh")
	body := fmt.Sprintf(`#!/bin/sh
set -eu
n=$(cat %q 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > %q
if [ "$n" -eq 1 ]; then
  echo "simulated build failure" >&2
  exit 1
fi
mkdir -p "$1/build-engram-tier/bin"
: > "$1/build-engram-tier/bin/llama-speculative"
echo "build ok"
`, counter, counter)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write build script: %v", err)
	}
	bin := filepath.Join(tree, "build-engram-tier", "bin", "llama-speculative")

	run := func(extra ...string) (string, error) {
		root := NewRoot()
		var out strings.Builder
		root.SetOut(&out)
		root.SetErr(&strings.Builder{})
		root.SetArgs(append([]string{"patch-llamacpp", "--llamacpp", tree, "--build-script", script}, extra...))
		err := root.Execute()
		return out.String(), err
	}
	buildCount := func(t *testing.T) string {
		t.Helper()
		data, err := os.ReadFile(counter)
		if err != nil {
			t.Fatalf("read build counter: %v", err)
		}
		return strings.TrimSpace(string(data))
	}

	// Run 1: patch applies, marker is written, build fails.
	if _, err := run("--rebuild"); err == nil || !strings.Contains(err.Error(), "rebuild failed") {
		t.Fatalf("first --rebuild error = %v, want rebuild failure", err)
	}
	if _, err := os.Stat(bin); err == nil {
		t.Fatal("instrumented binary exists after a failed build")
	}

	// Run 2: marker present, but --rebuild must still run the (now working) script.
	out, err := run("--rebuild")
	if err != nil {
		t.Fatalf("second --rebuild after failed build: %v\n%s", err, out)
	}
	if !strings.Contains(out, "already applied") || !strings.Contains(out, "rebuilt") {
		t.Fatalf("second --rebuild output missing already-applied/rebuilt markers:\n%s", out)
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("second --rebuild did not produce the instrumented binary: %v", err)
	}
	if got := buildCount(t); got != "2" {
		t.Fatalf("build script invocations = %s, want 2", got)
	}

	// Without --rebuild, the marked tree is still an idempotent no-op.
	out, err = run()
	if err != nil {
		t.Fatalf("patch-llamacpp on marked tree without --rebuild: %v\n%s", err, out)
	}
	if !strings.Contains(out, "nothing to do") {
		t.Fatalf("no-rebuild output = %q, want the nothing-to-do message", out)
	}
	if got := buildCount(t); got != "2" {
		t.Fatalf("no-rebuild run invoked the build script (count %s)", got)
	}
}

// TestProfileRejectsOverlappingOutputPaths guards the recorded-log data loss:
// --out/--csv truncated the heat log named by --heat-log (LoadLog opens it
// read-only, the writers truncate their target) and --out/--csv aliasing each
// other silently left only the CSV.
func TestProfileRejectsOverlappingOutputPaths(t *testing.T) {
	fixture := demoFixturePath(t)
	recorded, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("rec.log", recorded, 0o644); err != nil {
		t.Fatalf("write rec.log: %v", err)
	}
	alias := filepath.Join(dir, "alias.log")
	if err := os.Symlink("rec.log", alias); err != nil {
		t.Fatalf("create symlink alias: %v", err)
	}
	run := func(args ...string) (string, error) {
		root := NewRoot()
		var out strings.Builder
		root.SetOut(&out)
		root.SetErr(&strings.Builder{})
		root.SetArgs(append([]string{"profile", "--table-bytes", "64KiB", "--entry-bytes", "16", "--coverage", "0.9"}, args...))
		err := root.Execute()
		return out.String(), err
	}

	cases := []struct {
		name string
		args []string
	}{
		{"out same as heat log", []string{"--heat-log", "rec.log", "--out", "rec.log"}},
		{"csv same as heat log", []string{"--heat-log", "rec.log", "--csv", "rec.log"}},
		{"relative out alias", []string{"--heat-log", "rec.log", "--out", "./rec.log"}},
		{"symlink out alias", []string{"--heat-log", "rec.log", "--out", alias}},
		{"out and csv same path", []string{"--heat-log", "rec.log", "--out", "same", "--csv", "same"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := run(tc.args...)
			if err == nil {
				t.Fatalf("profile %v succeeded; want an output-path collision error", tc.args)
			}
			if strings.Contains(out, "report written") || strings.Contains(out, "CSV written") {
				t.Fatalf("rejected collision still reported a written artifact:\n%s", out)
			}
			got, err := os.ReadFile("rec.log")
			if err != nil {
				t.Fatalf("read rec.log: %v", err)
			}
			if string(got) != string(recorded) {
				t.Fatalf("rec.log was modified: %d bytes now, want the original %d", len(got), len(recorded))
			}
			if _, err := os.Stat("same"); err == nil {
				t.Fatal("rejected --out/--csv collision still created \"same\"")
			}
		})
	}

	// Distinct output paths keep working and leave the input untouched.
	outPath := filepath.Join(dir, "distinct.report")
	csvPath := filepath.Join(dir, "distinct.csv")
	out, err := run("--heat-log", "rec.log", "--out", outPath, "--csv", csvPath)
	if err != nil {
		t.Fatalf("profile with distinct outputs: %v", err)
	}
	if !strings.Contains(out, "report written to") || !strings.Contains(out, "pareto CSV written to") {
		t.Fatalf("distinct outputs did not report both artifacts:\n%s", out)
	}
	for _, p := range []string{outPath, csvPath} {
		if fi, err := os.Stat(p); err != nil || fi.Size() == 0 {
			t.Fatalf("expected non-empty output %s: %v", p, err)
		}
	}
	got, _ := os.ReadFile("rec.log")
	if string(got) != string(recorded) {
		t.Fatal("successful profile run modified rec.log")
	}
}

// TestBenchRejectsCSVOverwritingHeatLog is the bench twin: --csv truncated the
// heat log it was sweeping.
func TestBenchRejectsCSVOverwritingHeatLog(t *testing.T) {
	fixture := demoFixturePath(t)
	recorded, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("rec.log", recorded, 0o644); err != nil {
		t.Fatalf("write rec.log: %v", err)
	}
	run := func(csv string) (string, error) {
		root := NewRoot()
		var out strings.Builder
		root.SetOut(&out)
		root.SetErr(&strings.Builder{})
		root.SetArgs([]string{"bench", "--heat-log", "rec.log", "--csv", csv, "--table-bytes", "64KiB", "--entry-bytes", "16"})
		err := root.Execute()
		return out.String(), err
	}
	for _, csv := range []string{"rec.log", "./rec.log"} {
		out, err := run(csv)
		if err == nil {
			t.Fatalf("bench --csv %s succeeded; want a collision error", csv)
		}
		if strings.Contains(out, "bench CSV written") {
			t.Fatalf("rejected bench CSV collision still reported success:\n%s", out)
		}
		got, _ := os.ReadFile("rec.log")
		if string(got) != string(recorded) {
			t.Fatalf("bench --csv %s modified rec.log", csv)
		}
	}
	// Distinct CSV path still works.
	out, err := run("sweep.csv")
	if err != nil {
		t.Fatalf("bench with distinct --csv: %v", err)
	}
	if !strings.Contains(out, "bench CSV written to sweep.csv") {
		t.Fatalf("bench did not report the CSV artifact:\n%s", out)
	}
	if got, _ := os.ReadFile("rec.log"); string(got) != string(recorded) {
		t.Fatal("successful bench run modified rec.log")
	}
}

// TestServeMapsReportedColdGeometry pins serve's mapped cold region to the
// report it reads: serve used to map distinct_keys entries with a hardcoded
// 8-byte stride, so the 64 KiB demo printed "cold tier: 64.0 KiB" but mapped
// 3 entries x 8 bytes (24 bytes).
func TestServeMapsReportedColdGeometry(t *testing.T) {
	fixture := demoFixturePath(t)

	t.Run("64KiB demo with 16-byte entries", func(t *testing.T) {
		dir := t.TempDir()
		reportPath := filepath.Join(dir, "demo.report")
		root := NewRoot()
		var out strings.Builder
		root.SetOut(&out)
		root.SetErr(&strings.Builder{})
		root.SetArgs([]string{
			"profile", "--heat-log", fixture, "--table-bytes", "64KiB",
			"--entry-bytes", "16", "--coverage", "0.9", "--out", reportPath,
		})
		if err := root.Execute(); err != nil {
			t.Fatalf("profile: %v", err)
		}
		data, err := os.ReadFile(reportPath)
		if err != nil {
			t.Fatalf("read report: %v", err)
		}
		for _, want := range []string{"entry_bytes=16", "cold_entries=4094", "cold_bytes=65504"} {
			if !strings.Contains(string(data), want) {
				t.Fatalf("report summary missing %q:\n%s", want, data)
			}
		}
		t.Chdir(dir)
		serve := NewRoot()
		var served strings.Builder
		serve.SetOut(&served)
		serve.SetErr(&strings.Builder{})
		serve.SetArgs([]string{"serve", "--hotset", reportPath})
		if err := serve.Execute(); err != nil {
			t.Fatalf("serve: %v", err)
		}
		got := served.String()
		for _, want := range []string{"cold tier: 64.0 KiB on SSD", "cold region mapped: 4094 entries x 16 bytes"} {
			if !strings.Contains(got, want) {
				t.Fatalf("serve output missing %q:\n%s", want, got)
			}
		}
		fi, err := os.Stat(filepath.Join(dir, "engram-tier.cold.bin"))
		if err != nil {
			t.Fatalf("cold region file: %v", err)
		}
		if fi.Size() != 65504 {
			t.Fatalf("cold region size = %d, want 65504 (= cold_bytes)", fi.Size())
		}
	})

	t.Run("entry stride moves printed and mapped geometry together", func(t *testing.T) {
		dir := t.TempDir()
		reportPath := filepath.Join(dir, "demo4096.report")
		root := NewRoot()
		var out strings.Builder
		root.SetOut(&out)
		root.SetErr(&strings.Builder{})
		root.SetArgs([]string{
			"profile", "--heat-log", fixture, "--table-bytes", "64KiB",
			"--entry-bytes", "4096", "--coverage", "0.9", "--out", reportPath,
		})
		if err := root.Execute(); err != nil {
			t.Fatalf("profile: %v", err)
		}
		data, err := os.ReadFile(reportPath)
		if err != nil {
			t.Fatalf("read report: %v", err)
		}
		for _, want := range []string{"entry_bytes=4096", "cold_entries=14", "cold_bytes=57344"} {
			if !strings.Contains(string(data), want) {
				t.Fatalf("report summary missing %q:\n%s", want, data)
			}
		}
		t.Chdir(dir)
		serve := NewRoot()
		var served strings.Builder
		serve.SetOut(&served)
		serve.SetErr(&strings.Builder{})
		serve.SetArgs([]string{"serve", "--hotset", reportPath})
		if err := serve.Execute(); err != nil {
			t.Fatalf("serve: %v", err)
		}
		got := served.String()
		for _, want := range []string{"cold tier: 56.0 KiB on SSD", "cold region mapped: 14 entries x 4096 bytes"} {
			if !strings.Contains(got, want) {
				t.Fatalf("serve output missing %q:\n%s", want, got)
			}
		}
		fi, err := os.Stat(filepath.Join(dir, "engram-tier.cold.bin"))
		if err != nil {
			t.Fatalf("cold region file: %v", err)
		}
		if fi.Size() != 57344 {
			t.Fatalf("cold region size = %d, want 57344", fi.Size())
		}
	})
}
