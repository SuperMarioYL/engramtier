// Package cli wires the heat, tier, probe, report, and bench packages into the
// cobra command tree a user invokes as `engram-tier`. Each subcommand is a
// thin adapter: it parses flags, calls one package, and prints the result.
// All domain logic lives in the packages; the CLI owns only arg plumbing and
// process orchestration (running the patched llama.cpp, reading a heat log).
package cli

import (
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/SuperMarioYL/engramtier/internal/bench"
	"github.com/SuperMarioYL/engramtier/internal/heat"
	"github.com/SuperMarioYL/engramtier/internal/probe"
	"github.com/SuperMarioYL/engramtier/internal/report"
	"github.com/SuperMarioYL/engramtier/internal/tier"
)

// DefaultVersion is the version NewRoot reports via cobra's built-in
// --version flag. It is the single in-code source of the version string;
// cmd/engram-tier/main.go overrides it at link time for release builds
// (-ldflags "-X main.Version=..."), and TestVersionLockstep keeps it in
// step with VERSION, web/site.json, and docs/demo-results.json.
const DefaultVersion = "0.5.0"

// defaultHeatLogPath is where a run without --heat-log writes (and reads) its
// heat log: the probe's default output file, profile/bench's --simulate target,
// and the file the mutual-exclusion error names. One constant so those cannot
// drift apart.
const defaultHeatLogPath = "engram-tier.heat.log"

// simulatedLogMarker marks a heat log that writeSimulatedLog created. --simulate
// may replace a file carrying this marker (a prior simulated log) but must
// never truncate a recorded log — the shared default path is also the probe's
// output file. Collector.LoadLog skips the marker as an ordinary comment.
const simulatedLogMarker = "# engram-tier simulated log v1"

// NewRoot builds the command tree. It is exported so cmd/engram-tier/main.go
// can wire it to os.Args without duplicating the command definitions here.
func NewRoot() *cobra.Command {
	root := &cobra.Command{
		Use:     "engram-tier",
		Version: DefaultVersion,
		Short:   "Profile Qwen3.8 n-gram table access heat and offload the cold majority to SSD",
		Long: `EngramTier instruments the keyed n-gram lookup in a patched llama.cpp to
measure which entries of Qwen3.8-Flash-Next's ~24GiB n-gram table your workload
actually hits, then reports the hot-set Pareto curve and the cold-region size
that can be offloaded to SSD/NVMe.

  engram-tier patch-llamacpp --llamacpp ~/src/llama.cpp
  engram-tier profile --model qwen3.8-flash-next-q4.gguf --prompt prompt.txt --tokens 512
  engram-tier serve   --model qwen3.8-flash-next-q4.gguf --hotset profile.report`,
		SilenceUsage:  true,
		SilenceErrors: true, // main.go prints the returned error; cobra must not print a second copy
	}
	root.AddCommand(
		newPatchLlamaCppCmd(),
		newProfileCmd(),
		newServeCmd(),
		newBenchCmd(),
		newMCPCmd(),
	)
	return root
}

// newPatchLlamaCppCmd implements `engram-tier patch-llamacpp`: apply the
// vendored probe to a llama.cpp checkout and (optionally) rebuild it.
func newPatchLlamaCppCmd() *cobra.Command {
	var (
		llamacpp    string
		rebuild     bool
		buildScript string
		force       bool
	)
	c := &cobra.Command{
		Use:   "patch-llamacpp",
		Short: "Apply the n-gram access-heat probe to a llama.cpp checkout",
		Long: `Applies the vendored probe patch (internal/probe/llamacpp-ngram.patch) to a
llama.cpp source tree, adding a per-key emitter at the n-gram cache lookup
sites in common/ngram-cache.cpp, gated by ENGRAM_TIER_PROFILE=1. Verified
against llama.cpp master 96ffdc41ceb055e1c2d3d96667ae6d9f0ccb710b; newer or
older trees may not accept the patch (go test ./internal/probe/ checks it
against a vendored copy of that file). With --rebuild, runs
scripts/build-llamacpp.sh to produce the instrumented binary; an explicit
--rebuild still runs the build when the probe marker is already present. A
tree already carrying the probe marker is otherwise left alone unless --force.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			alreadyApplied := false
			if err := probe.Apply(llamacpp, force); err != nil {
				if err == probe.ErrAlreadyApplied {
					alreadyApplied = true
				} else {
					return err
				}
			}
			if alreadyApplied {
				if !rebuild {
					fmt.Fprintln(cmd.OutOrStdout(), "probe already applied — nothing to do")
					return nil
				}
				// An explicit --rebuild must run even with the marker present: a
				// previous --rebuild may have failed after writing the marker, and
				// short-circuiting here would hide the failed build forever.
				fmt.Fprintln(cmd.OutOrStdout(), "probe already applied — rebuilding")
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "probe applied to", llamacpp)
			}
			if rebuild {
				script := buildScript
				if script == "" {
					script = "scripts/build-llamacpp.sh"
				}
				bc := exec.Command("/bin/sh", script, llamacpp)
				bc.Stdout = cmd.OutOrStdout()
				bc.Stderr = cmd.ErrOrStderr()
				if err := bc.Run(); err != nil {
					return fmt.Errorf("rebuild failed: %w", err)
				}
				fmt.Fprintln(cmd.OutOrStdout(), "instrumented llama.cpp rebuilt")
			}
			return nil
		},
	}
	c.Flags().StringVar(&llamacpp, "llamacpp", "", "path to the llama.cpp checkout root (required)")
	c.Flags().BoolVar(&rebuild, "rebuild", false, "rebuild the instrumented llama.cpp binary after patching")
	c.Flags().StringVar(&buildScript, "build-script", "", "path to build-llamacpp.sh (default scripts/build-llamacpp.sh)")
	c.Flags().BoolVar(&force, "force", false, "re-apply the patch even if the marker is present")
	_ = c.MarkFlagRequired("llamacpp")
	return c
}

// newProfileCmd implements `engram-tier profile`: produce the access-heat
// report. The real path runs a patched llama.cpp with ENGRAM_TIER_PROFILE=1 to
// emit a heat log, then aggregates it; --heat-log reads a log produced by a
// prior run; --simulate synthesizes a sparse heat log so the tool is
// demonstrable without a 24GiB model.
func newProfileCmd() *cobra.Command {
	var (
		model       string
		promptFile  string
		tokens      int
		heatLog     string
		llamacppBin string
		simulate    bool
		simDistinct int
		simAlpha    float64
		out         string
		csvOut      string
		tableBytes  string
		entryBytes  int
		coverage    float64
	)
	c := &cobra.Command{
		Use:   "profile",
		Short: "Run one instrumented session and print the n-gram access-heat report",
		RunE: func(cmd *cobra.Command, args []string) error {
			if simulate && heatLog != "" {
				return fmt.Errorf("profile: --simulate and --heat-log are mutually exclusive — --simulate writes a synthetic log (default %s), --heat-log reads a recorded one", defaultHeatLogPath)
			}
			tb, err := parseBytes(tableBytes)
			if err != nil {
				return fmt.Errorf("profile: %w", err)
			}
			if err := validateTableGeometry(tb, float64(entryBytes)); err != nil {
				return fmt.Errorf("profile: %w", err)
			}
			if err := validateCoverage(coverage); err != nil {
				return fmt.Errorf("profile: %w", err)
			}

			logPath := heatLog
			if logPath == "" {
				logPath = defaultHeatLogPath
			}
			if err := rejectOutputCollisions("profile", logPath, out, csvOut); err != nil {
				return err
			}

			if simulate {
				if err := writeSimulatedLog(logPath, simDistinct, simAlpha); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "wrote simulated heat log: %s\n", logPath)
			} else if heatLog == "" && llamacppBin != "" && model != "" {
				// Run the instrumented llama.cpp to produce the heat log.
				if err := runInstrumented(llamacppBin, model, promptFile, tokens, logPath, cmd.OutOrStdout()); err != nil {
					return err
				}
			} else if heatLog == "" {
				return fmt.Errorf("profile: provide --heat-log <path>, or --simulate, or --llamacpp-bin + --model to run a real session")
			}

			col := heat.NewCollector()
			if err := col.LoadLog(logPath); err != nil {
				return err
			}
			if col.Total() == 0 {
				return fmt.Errorf("profile: heat log %s contains no lookups — the probe may not have run (stale or truncated file)", logPath)
			}
			hm := col.HeatMap()

			spec := report.Spec{
				TableBytes:     tb,
				EntryBytes:     float64(entryBytes),
				Coverage:       coverage,
				SparsityThresh: 0.10,
				SparsityMin:    0.80,
			}
			rep := report.Build(hm, spec)
			fmt.Fprint(cmd.OutOrStdout(), rep.Text)

			if out != "" {
				if err := report.Write(out, rep); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "report written to %s\n", out)
			}
			if csvOut != "" {
				f, err := os.Create(csvOut)
				if err != nil {
					return err
				}
				defer f.Close()
				if err := report.WriteCSV(f, hm); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "pareto CSV written to %s\n", csvOut)
			}
			return nil
		},
	}
	c.Flags().StringVar(&model, "model", "", "path to the GGUF model (real-session mode)")
	c.Flags().StringVar(&promptFile, "prompt", "", "prompt file (real-session mode)")
	c.Flags().IntVar(&tokens, "tokens", 512, "tokens to generate (real-session mode)")
	c.Flags().StringVar(&heatLog, "heat-log", "", "read a heat log produced by a prior run instead of running llama.cpp")
	c.Flags().StringVar(&llamacppBin, "llamacpp-bin", "", "path to the instrumented llama.cpp binary (real-session mode)")
	c.Flags().BoolVar(&simulate, "simulate", false, "synthesize a sparse heat log for a no-model demo")
	c.Flags().IntVar(&simDistinct, "simulate-distinct", 200000, "distinct keys in the simulated table")
	c.Flags().Float64Var(&simAlpha, "simulate-alpha", 1.2, "Zipf alpha (higher = sparser); 1.0 = uniform-ish")
	c.Flags().StringVar(&out, "out", "", "write the profile report (text + machine summary) to this path")
	c.Flags().StringVar(&csvOut, "csv", "", "write the full Pareto curve as CSV to this path")
	c.Flags().StringVar(&tableBytes, "table-bytes", "24GiB", "total n-gram table size")
	c.Flags().IntVar(&entryBytes, "entry-bytes", 4096, "bytes per n-gram table entry (Qwen3.8 ~1024-dim float32 embedding)")
	c.Flags().Float64Var(&coverage, "coverage", 0.95, "lookup coverage the hot working set must reach")
	return c
}

// newServeCmd implements `engram-tier serve`. m2 wires the cold-tier runtime
// into the live lookup path; until then it composes the tier + LRU against the
// profile report and reports the planned hot/cold split, marking the live
// integration as an m2 TODO.
func newServeCmd() *cobra.Command {
	var (
		hotset    string
		coldFile  string
		cacheSize int
	)
	c := &cobra.Command{
		Use:   "serve",
		Short: "Run Qwen3.8 with the cold tier on SSD (m2)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if hotset == "" {
				return fmt.Errorf("serve: --hotset <profile.report> is required (run `engram-tier profile --out ...` first)")
			}
			sum, err := readSummary(hotset)
			if err != nil {
				return fmt.Errorf("serve: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "EngramTier serve (m2 preview)\n")
			fmt.Fprintf(cmd.OutOrStdout(), "===========================\n")
			fmt.Fprintf(cmd.OutOrStdout(), "hotset:   %d keys (%.1f%% of %d distinct) = %s RAM\n",
				sum.HotKeys, sum.HotFraction*100, sum.DistinctKeys, heat.FormatBytes(sum.HotBytes))
			fmt.Fprintf(cmd.OutOrStdout(), "cold tier: %s on SSD (%s)\n", heat.FormatBytes(sum.ColdBytes), coldFile)
			fmt.Fprintf(cmd.OutOrStdout(), "sparse:   %v — %s\n", sum.Sparse, sum.SparsityNote)

			// Compose the cold-tier components to prove they assemble; the live
			// lookup-path wiring is the m2 milestone and is not yet built.
			t, err := tier.NewMMapTier(coldFile, sum.ColdEntries, int64(sum.EntryBytes))
			if err != nil {
				return fmt.Errorf("serve: cold tier init failed: %w", err)
			}
			defer t.Close()
			cache := tier.NewLRU(cacheSize)
			lookup := &tier.TieredLookup{Cold: t, Cache: cache}
			_ = lookup
			fmt.Fprintf(cmd.OutOrStdout(), "\nm2 TODO: wire TieredLookup into the patched n-gram lookup site\n")
			fmt.Fprintf(cmd.OutOrStdout(), "cold region mapped: %d entries x %d bytes\n", t.Count(), t.EntryBytes())
			return nil
		},
	}
	c.Flags().StringVar(&hotset, "hotset", "", "path to the profile report from `engram-tier profile --out` (required)")
	c.Flags().StringVar(&coldFile, "cold-file", "engram-tier.cold.bin", "path to the SSD-mapped cold region file")
	c.Flags().IntVar(&cacheSize, "cache-size", 4096, "LRU hot-cache capacity (cold lookups absorbed in RAM)")
	_ = c.MarkFlagRequired("hotset")
	return c
}

// newBenchCmd implements `engram-tier bench`: sweep hot-set coverage and emit
// the benchmark table + CSV (the m3 artifact). It needs a heat log produced by
// `profile`; like profile it accepts --simulate to run without a model.
func newBenchCmd() *cobra.Command {
	var (
		heatLog     string
		simulate    bool
		simDistinct int
		simAlpha    float64
		tableBytes  string
		entryBytes  int
		csvOut      string
	)
	c := &cobra.Command{
		Use:   "bench",
		Short: "Sweep hot-set coverage and print the throughput-loss table (m3)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if simulate && heatLog != "" {
				return fmt.Errorf("bench: --simulate and --heat-log are mutually exclusive — --simulate writes a synthetic log (default %s), --heat-log reads a recorded one", defaultHeatLogPath)
			}
			tb, err := parseBytes(tableBytes)
			if err != nil {
				return fmt.Errorf("bench: %w", err)
			}
			if err := validateTableGeometry(tb, float64(entryBytes)); err != nil {
				return fmt.Errorf("bench: %w", err)
			}

			logPath := heatLog
			if logPath == "" {
				logPath = defaultHeatLogPath
			}
			if err := rejectOutputCollisions("bench", logPath, "", csvOut); err != nil {
				return err
			}
			if simulate {
				if err := writeSimulatedLog(logPath, simDistinct, simAlpha); err != nil {
					return err
				}
			}
			col := heat.NewCollector()
			if err := col.LoadLog(logPath); err != nil {
				return err
			}
			if col.Total() == 0 {
				return fmt.Errorf("bench: heat log %s contains no lookups — the probe may not have run (stale or truncated file)", logPath)
			}
			rows := bench.Sweep(bench.Spec{
				Heat:       col.HeatMap(),
				TableBytes: tb,
				EntryBytes: float64(entryBytes),
				Model:      bench.DefaultModel(),
			})
			fmt.Fprint(cmd.OutOrStdout(), bench.TextTable(rows))
			if csvOut != "" {
				f, err := os.Create(csvOut)
				if err != nil {
					return err
				}
				defer f.Close()
				if err := bench.WriteCSV(f, rows); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "\nbench CSV written to %s\n", csvOut)
			}
			return nil
		},
	}
	c.Flags().StringVar(&heatLog, "heat-log", "", "heat log to sweep (default engram-tier.heat.log)")
	c.Flags().BoolVar(&simulate, "simulate", false, "synthesize a sparse heat log for a no-model demo")
	c.Flags().IntVar(&simDistinct, "simulate-distinct", 200000, "distinct keys in the simulated table")
	c.Flags().Float64Var(&simAlpha, "simulate-alpha", 1.2, "Zipf alpha (higher = sparser)")
	c.Flags().StringVar(&tableBytes, "table-bytes", "24GiB", "total n-gram table size")
	c.Flags().IntVar(&entryBytes, "entry-bytes", 4096, "bytes per n-gram table entry (Qwen3.8 ~1024-dim float32 embedding)")
	c.Flags().StringVar(&csvOut, "csv", "", "write the sweep as CSV to this path")
	return c
}

// newMCPCmd is the MCP roadmap stub. The heat map becomes an MCP tool in v0.2
// so agent stacks can query a working set; v0.1 ships the CLI. MCP is the
// interop layer the profiler plugs into, not a v0.1 dependency.
func newMCPCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Expose the heat map as an MCP tool (roadmap, v0.2)",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Fprintln(cmd.OutOrStdout(), "engram-tier mcp serve is a v0.2 roadmap item.")
			fmt.Fprintln(cmd.OutOrStdout(), "The heat map will be exposed as an MCP tool so agent stacks can query a working set;")
			fmt.Fprintln(cmd.OutOrStdout(), "see the Roadmap section of the README.")
		},
	}
}

// runInstrumented invokes the patched llama.cpp binary with the profile gate
// set so it streams the heat log, then returns. The GGUF model and prompt are
// forwarded verbatim; the caller owns ensuring the binary was built from a
// patched tree.
// llamaCliArgs builds the llama-cli invocation for a real instrumented
// session: model, token budget, and — when the user supplied one — the prompt
// file. llama-cli reads a prompt FILE through -f; its -p takes the literal
// prompt text (llama.cpp tools/cli/README.md), so forwarding a file path to
// -p would profile a workload whose prompt is the path string.
func llamaCliArgs(model, promptFile string, tokens int) []string {
	args := []string{"-m", model, "-n", strconv.Itoa(tokens)}
	if promptFile != "" {
		args = append(args, "-f", promptFile)
	}
	return args
}

func runInstrumented(bin, model, promptFile string, tokens int, logPath string, out interface{}) error {
	if _, err := os.Stat(bin); err != nil {
		return fmt.Errorf("llama.cpp binary not found: %w", err)
	}
	if _, err := os.Stat(model); err != nil {
		return fmt.Errorf("model not found: %w", err)
	}
	// Every real session starts from a fresh heat log: the probe appends to
	// $ENGRAM_TIER_HEAT_LOG, so a stale log from an earlier run would silently
	// merge into this session's report. A header-only file keeps the log valid
	// when the binary exits 0 without writing, so the caller's col.Total()==0
	// guard fails the run instead of reporting stale totals.
	if err := resetHeatLog(logPath); err != nil {
		return err
	}
	args := llamaCliArgs(model, promptFile, tokens)
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "ENGRAM_TIER_PROFILE=1", "ENGRAM_TIER_HEAT_LOG="+logPath)
	cmd.Stdout = nil
	if w, ok := out.(interface{ Write([]byte) (int, error) }); ok {
		cmd.Stdout = w
	}
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// resetHeatLog replaces path with a header-only heat log so a new session
// starts from an empty collected stream.
func resetHeatLog(path string) error {
	if err := os.WriteFile(path, []byte(heat.HeatLogHeader+"\n"), 0o644); err != nil {
		return fmt.Errorf("reset heat log %s: %w", path, err)
	}
	return nil
}

// isSimulatedLog reports whether path is a log writeSimulatedLog created, i.e.
// carries the simulated-log marker comment. It stops at the first lookup line
// so a recorded log that happens to mention the marker text later is not
// mistaken for synthetic data.
func isSimulatedLog(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == simulatedLogMarker {
			return true
		}
		if line != "" && !strings.HasPrefix(line, "#") {
			return false
		}
	}
	return false
}

// writeSimulatedLog synthesizes a heat log whose lookup counts follow a Zipf
// distribution parameterized by alpha. Higher alpha concentrates lookups on a
// few keys (sparser); alpha=1 is near-uniform. The log carries the heat header
// and one key per line, matching what the patched probe emits.
func writeSimulatedLog(path string, distinct int, alpha float64) error {
	// Never truncate a recorded heat log: only a file this command created
	// (marked with simulatedLogMarker) or an empty/absent path may be replaced.
	if info, err := os.Stat(path); err == nil && info.Size() > 0 && !isSimulatedLog(path) {
		return fmt.Errorf("refusing to overwrite %s: it holds a recorded heat log, not a simulated one; move or remove it to preserve the recording before using --simulate", path)
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteString(heat.HeatLogHeader + "\n" + simulatedLogMarker + "\n"); err != nil {
		return err
	}
	// Zipf over ranks 1..distinct: p(k) ~ 1/k^alpha, normalized. A small key
	// space (3 two-token combos) keeps the log compact while preserving the
	// heavy tail a real sparse table would show. math/rand/v2 defines no
	// Zipf for s <= 1 (NewZipf returns nil and calling Uint64 on it panics),
	// so the "uniform-ish" alpha values the flag help documents sample
	// uniformly over the same rank space instead.
	if distinct < 1 {
		distinct = 1
	}
	r := rand.New(rand.NewPCG(1, 2))
	var nextRank func() uint64
	if alpha > 1.0 {
		// imu is the maximum value Uint64 returns, so distinct-1 keeps the
		// rank space at exactly [1, distinct] — matching the flag's
		// "distinct keys in the simulated table" contract.
		z := rand.NewZipf(r, alpha, 1.0, uint64(distinct)-1)
		nextRank = func() uint64 { return z.Uint64() + 1 }
	} else {
		nextRank = func() uint64 { return r.Uint64N(uint64(distinct)) + 1 }
	}
	const lookups = 5000
	for i := 0; i < lookups; i++ {
		rank := nextRank()
		// Map a rank to a plausible 2-token key: token0 = rank mod vocab,
		// token1 = rank / vocab. Keeps keys distinct and realistic-sized.
		const vocab = 128000
		t0 := uint32(rank % vocab)
		t1 := uint32(rank / vocab)
		key := heat.NGramKey{N: 2, Tok: [3]uint32{t0, t1, 0}}
		if _, err := f.WriteString(key.String() + "\n"); err != nil {
			return err
		}
	}
	return nil
}

// parseBytes converts a size string with optional binary/decimal suffix to
// bytes. Supports B, KB/MB/GB/TB (decimal) and KiB/MiB/GiB/TiB (binary). A bare
// number is bytes.
func parseBytes(s string) (float64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	mult := 1.0
	lower := strings.ToLower(s)
	cases := []struct {
		suffix string
		factor float64
	}{
		{"tib", 1 << 40}, {"gib", 1 << 30}, {"mib", 1 << 20}, {"kib", 1 << 10},
		{"tb", 1e12}, {"gb", 1e9}, {"mb", 1e6}, {"kb", 1e3}, {"b", 1},
	}
	for _, c := range cases {
		if strings.HasSuffix(lower, c.suffix) {
			mult = c.factor
			s = s[:len(s)-len(c.suffix)]
			break
		}
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: %w", s, err)
	}
	return n * mult, nil
}

// validateTableGeometry rejects a table size or entry stride the report cannot
// turn into a meaningful number. heat.WorkingSet answers a non-positive stride
// with (0,0,0) and ColdRegionBytes with 0, so without this check
// `profile --entry-bytes 0` printed a 0 B cold region for a 64 KiB table (the
// tool's headline answer inverted) while exiting 0, and a negative stride also
// produced negative "bytes hot" cells. NaN reaches the same place because
// strconv.ParseFloat accepts it.
func validateTableGeometry(tableBytes, entryBytes float64) error {
	if !(tableBytes > 0) || math.IsInf(tableBytes, 1) {
		return fmt.Errorf("--table-bytes must be a positive, finite size, got %g", tableBytes)
	}
	if !(entryBytes > 0) || math.IsInf(entryBytes, 1) {
		return fmt.Errorf("--entry-bytes must be a positive entry stride, got %g", entryBytes)
	}
	return nil
}

// validateCoverage rejects a lookup-coverage target outside (0,1]. report.Build
// silently replaces Coverage <= 0 with its 0.95 default (so an explicit
// `--coverage 0` reported 95%) and only clamps >1 inside the analysis, after
// the report has already printed the caller's value as the goal ("150% of
// lookups").
func validateCoverage(coverage float64) error {
	if !(coverage > 0) || coverage > 1 {
		return fmt.Errorf("--coverage must be in (0, 1], got %g", coverage)
	}
	return nil
}

// resolvePath returns a canonical absolute path for p: it resolves symlinks
// when the path exists, and resolves the parent directory when the final
// component does not exist yet, so relative and symlinked aliases of one
// target compare equal.
func resolvePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r, nil
	}
	dir, base := filepath.Dir(abs), filepath.Base(abs)
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(r, base), nil
	}
	return abs, nil
}

// pathsCollide reports whether a and b name the same file, following symlinks
// and hard links via os.SameFile when both exist and falling back to the
// canonical path for not-yet-created outputs.
func pathsCollide(a, b string) (bool, error) {
	if a == "" || b == "" {
		return false, nil
	}
	if fiA, errA := os.Stat(a); errA == nil {
		if fiB, errB := os.Stat(b); errB == nil && os.SameFile(fiA, fiB) {
			return true, nil
		}
	}
	ra, err := resolvePath(a)
	if err != nil {
		return false, err
	}
	rb, err := resolvePath(b)
	if err != nil {
		return false, err
	}
	return ra == rb, nil
}

// rejectOutputCollisions refuses output paths that alias the input heat log or
// each other. report.Write and the CSV writers truncate their targets, while
// LoadLog opens the heat log read-only, so an --out/--csv path resolving to the
// recorded log silently destroys it (and --out/--csv pointing at each other
// silently leaves only one artifact).
func rejectOutputCollisions(command, heatLogPath, out, csvOut string) error {
	outputs := []struct{ flag, path string }{
		{"--out", out},
		{"--csv", csvOut},
	}
	for i, o := range outputs {
		if o.path == "" {
			continue
		}
		same, err := pathsCollide(heatLogPath, o.path)
		if err != nil {
			return fmt.Errorf("%s: resolve %s path: %w", command, o.flag, err)
		}
		if same {
			return fmt.Errorf("%s: %s %q resolves to the same file as the heat log %q; writing it would overwrite the recorded log — choose a distinct output path", command, o.flag, o.path, heatLogPath)
		}
		for _, other := range outputs[:i] {
			if other.path == "" {
				continue
			}
			same, err := pathsCollide(other.path, o.path)
			if err != nil {
				return fmt.Errorf("%s: resolve %s path: %w", command, other.flag, err)
			}
			if same {
				return fmt.Errorf("%s: %s %q and %s %q resolve to the same file; choose distinct output paths", command, other.flag, other.path, o.flag, o.path)
			}
		}
	}
	return nil
}

// summaryPair is the subset of the machine-readable report block serve reads.
// Kept here rather than in the report package because the wire format is a CLI
// concern (the report writes it; only the CLI parses it back).
type summaryPair struct {
	TotalLookups uint64
	DistinctKeys int
	Coverage     float64
	HotKeys      int
	HotFraction  float64
	HotBytes     float64
	ColdBytes    float64
	EntryBytes   float64
	ColdEntries  int64
	Sparse       bool
	SparsityNote string
}

// readSummary parses the machine-readable block that report.Write appends to a
// profile report. It tolerates the human text above it by scanning for the
// `key=value` lines under the known header.
//
// A file that yields no distinct keys is rejected: every strconv error is
// ignored here, so without this check "this is not a report" and "this report
// has zero values" are the same struct, and serve printed a zero-value preview
// before failing three layers down in tier.NewMMapTier with "entry count must
// be positive". profile refuses zero-lookup logs, so a genuine report always
// carries at least one key.
func readSummary(path string) (summaryPair, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return summaryPair{}, err
	}
	var s summaryPair
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, "=") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		k, v := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		switch k {
		case "total_lookups":
			s.TotalLookups, _ = strconv.ParseUint(v, 10, 64)
		case "distinct_keys":
			s.DistinctKeys, _ = strconv.Atoi(v)
		case "coverage":
			s.Coverage, _ = strconv.ParseFloat(v, 64)
		case "hot_keys":
			s.HotKeys, _ = strconv.Atoi(v)
		case "hot_fraction":
			s.HotFraction, _ = strconv.ParseFloat(v, 64)
		case "hot_bytes":
			s.HotBytes, _ = strconv.ParseFloat(v, 64)
		case "cold_bytes":
			s.ColdBytes, _ = strconv.ParseFloat(v, 64)
		case "entry_bytes":
			s.EntryBytes, _ = strconv.ParseFloat(v, 64)
		case "cold_entries":
			s.ColdEntries, _ = strconv.ParseInt(v, 10, 64)
		case "sparse":
			s.Sparse = v == "true"
		case "sparsity_note":
			s.SparsityNote = v
		}
	}
	if s.DistinctKeys <= 0 {
		return summaryPair{}, fmt.Errorf("%s is not an engram-tier profile report (no machine-readable summary with distinct_keys > 0); regenerate it with `engram-tier profile --out <path>`", path)
	}
	return s, nil
}
