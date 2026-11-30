package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func loadAnthropicAPIKey(repoRoot string) string {
	if v := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")); v != "" {
		return v
	}
	// Narrow loader matching benchmarks/run.py: read ONLY ANTHROPIC_API_KEY from
	// repo-root .env.local (or shared primary checkout .env.local when in a worktree).
	candidates := []string{
		filepath.Join(repoRoot, ".env.local"),
		filepath.Join(repoRoot, "..", "..", "..", ".env.local"),
	}
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if ok && strings.TrimSpace(k) == "ANTHROPIC_API_KEY" {
				v = strings.Trim(strings.TrimSpace(v), `"'`)
				if v != "" {
					return v
				}
			}
		}
	}
	return ""
}

func findRepoRoot() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir := wd
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err2 := os.Stat(filepath.Join(dir, "engine", "trim2")); err2 == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not locate caveman repo root from %s", wd)
		}
		dir = parent
	}
}

func main() {
	mode := flag.String("mode", "offline", "Benchmark mode: offline (real proxy binaries + mock upstream), claude (real wrapped Claude Code CLI + caveman-mcp CCR), or live (direct Anthropic API + caveman_retrieve loop)")
	model := flag.String("model", "claude-sonnet-5-5", "Anthropic model ID")
	trials := flag.Int("trials", 1, "Number of trials per task per arm in claude/live mode")
	baseRef := flag.String("base-ref", "HEAD", "Optional git ref for legacy baseline arm (only used with --all-arms)")
	headRef := flag.String("head-ref", "HEAD", "Git ref for the Caveman binary under test")
	outDir := flag.String("out", "", "Output directory for JSON/MD/HTML reports (defaults to benchmarks/trim2-bench/results)")
	taskFilter := flag.String("tasks", "", "Optional comma-separated task IDs to run")
	armFilter := flag.String("arms", "", "Optional comma-separated arm names to run (defaults to direct,caveman)")
	allArms := flag.Bool("all-arms", false, "Also run legacy ablation arms (engine_only, trim2_v500)")
	rerender := flag.String("rerender", "", "Optional path to an existing results JSON to re-render Markdown/HTML reports from")
	trace := flag.Bool("trace", false, "Log tool-call and proxy transform traces whenever a task triggers CCR recovery or fails")
	flag.Parse()

	if strings.TrimSpace(*rerender) != "" {
		raw, err := os.ReadFile(*rerender)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read rerender json: %v\n", err)
			os.Exit(1)
		}
		var rep BenchReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			fmt.Fprintf(os.Stderr, "parse rerender json: %v\n", err)
			os.Exit(1)
		}
		dir := *outDir
		if dir == "" {
			dir = filepath.Dir(*rerender)
		}
		jsonPath, mdPath, htmlPath, err := writeReportArtifacts(dir, rep)
		if err != nil {
			fmt.Fprintf(os.Stderr, "write rerender artifacts: %v\n", err)
			os.Exit(1)
		}
		fmt.Println(renderMarkdownReport(rep))
		fmt.Fprintf(os.Stderr, "\nArtifacts written:\n  JSON: %s\n  MD:   %s\n  HTML: %s\n", jsonPath, mdPath, htmlPath)
		return
	}

	if *mode != "offline" && *mode != "live" && *mode != "claude" {
		fmt.Fprintf(os.Stderr, "unsupported --mode %q (want offline, claude, or live)\n", *mode)
		os.Exit(2)
	}

	repoRoot, err := findRepoRoot()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	if *outDir == "" {
		*outDir = filepath.Join(repoRoot, "benchmarks", "trim2-bench", "results")
	}

	var apiKey string
	if *mode == "live" {
		apiKey = loadAnthropicAPIKey(repoRoot)
		if apiKey == "" {
			fmt.Fprintln(os.Stderr, "error: ANTHROPIC_API_KEY not found in environment or .env.local")
			os.Exit(1)
		}
	}

	tasks, corpusSHA, err := buildBenchmarkTasks(repoRoot)
	if err != nil {
		fmt.Fprintf(os.Stderr, "build tasks: %v\n", err)
		os.Exit(1)
	}
	if strings.TrimSpace(*taskFilter) != "" {
		allow := strings.Split(*taskFilter, ",")
		for i := range allow {
			allow[i] = strings.TrimSpace(allow[i])
		}
		var filtered []BenchTask
		for _, tk := range tasks {
			if slices.Contains(allow, tk.ID) {
				filtered = append(filtered, tk)
			}
		}
		tasks = filtered
	}
	if len(tasks) == 0 {
		fmt.Fprintln(os.Stderr, "error: no benchmark tasks matched")
		os.Exit(1)
	}

	binDir, err := os.MkdirTemp("", "trim2-bench-bins-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mkdtemp bins: %v\n", err)
		os.Exit(1)
	}
	defer os.RemoveAll(binDir)

	var armAllow []string
	if strings.TrimSpace(*armFilter) != "" {
		armAllow = strings.Split(*armFilter, ",")
		for i := range armAllow {
			armAllow[i] = strings.TrimSpace(armAllow[i])
		}
	} else if !*allArms {
		armAllow = []string{"direct", "caveman"}
	}
	needBase := (*allArms || slices.Contains(armAllow, "trim2_v500")) && *baseRef != *headRef

	fmt.Fprintf(os.Stderr, "Building real caveman-proxy, caveman-mcp & codemode binaries for head=%s...\n", *headRef)
	headProxy, headMCP, headCM, headSHA, err := buildProxyForRef(repoRoot, *headRef, binDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "build head ref %s: %v\n", *headRef, err)
		os.Exit(1)
	}
	baseProxy, baseMCP, baseCM, baseSHA := headProxy, headMCP, headCM, headSHA
	if needBase {
		baseProxy, baseMCP, baseCM, baseSHA, err = buildProxyForRef(repoRoot, *baseRef, binDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "build base ref %s: %v\n", *baseRef, err)
			os.Exit(1)
		}
	}
	fmt.Fprintf(os.Stderr, "Built head=%s cleanly.\n", headSHA)

	arms := []ArmSpec{
		{
			Name:       "direct",
			Label:      "Direct (no compression)",
			GitRef:     headSHA,
			BinPath:    headProxy,
			MCPBinPath: headMCP,
			Mode:       "record",
			TrimLevel:  "off",
			CodeModeFn: func(rawLog string) (string, string, error) {
				out, err := runCodeModeProbe(headCM, rawLog)
				return out, "", err
			},
		},
		{
			Name:       "engine_only",
			Label:      "Engine only (trim off)",
			GitRef:     headSHA,
			BinPath:    headProxy,
			MCPBinPath: headMCP,
			Mode:       "compress",
			TrimLevel:  "off",
			CodeModeFn: func(rawLog string) (string, string, error) {
				out, err := runCodeModeProbe(baseCM, rawLog)
				return out, "", err
			},
		},
		{
			Name:       "trim2_v500",
			Label:      "v5.0.0 trim-2 (legacy)",
			GitRef:     baseSHA,
			BinPath:    baseProxy,
			MCPBinPath: baseMCP,
			Mode:       "compress",
			TrimLevel:  "smart_max",
			CodeModeFn: func(rawLog string) (string, string, error) {
				out, err := runCodeModeProbe(baseCM, rawLog)
				return out, "", err
			},
		},
		{
			Name:       "caveman",
			Label:      "Caveman (trim-2 smart_max)",
			GitRef:     headSHA,
			BinPath:    headProxy,
			MCPBinPath: headMCP,
			Mode:       "compress",
			TrimLevel:  "smart_max",
			CodeModeFn: func(rawLog string) (string, string, error) {
				out, err := runCodeModeProbe(headCM, rawLog)
				return out, "", err
			},
		},
	}

	if len(armAllow) > 0 {
		var filtered []ArmSpec
		for _, a := range arms {
			if slices.Contains(armAllow, a.Name) {
				filtered = append(filtered, a)
			}
		}
		arms = filtered
	}

	var allResults []TaskArmResult
	if *mode == "claude" {
		allResults, err = runAllClaudeArms(arms, tasks, *model, *trials, *trace)
		if err != nil {
			fmt.Fprintf(os.Stderr, "claude mode failed: %v\n", err)
			os.Exit(1)
		}
	} else {
		for _, arm := range arms {
			fmt.Fprintf(os.Stderr, "\n=== Running arm: %s (%s @ %s) ===\n", arm.Name, arm.Label, arm.GitRef)
			var rs []TaskArmResult
			if *mode == "offline" {
				rs, err = runOfflineArm(arm, tasks, *model)
			} else {
				rs, err = runLiveArm(arm, tasks, *model, apiKey, *trials)
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "arm %s failed: %v\n", arm.Name, err)
				os.Exit(1)
			}
			allResults = append(allResults, rs...)
		}
	}

	basis := "inferred"
	if *mode == "live" || *mode == "claude" {
		basis = "benchmark_counterfactual"
	}
	taskOrder := make([]string, 0, len(tasks))
	taskMeta := make(map[string]TaskHeader, len(tasks))
	for _, tk := range tasks {
		taskOrder = append(taskOrder, tk.ID)
		taskMeta[tk.ID] = TaskHeader{
			Category:    tk.Category,
			Shape:       tk.Shape,
			FailClosed:  tk.FailClosed,
			Description: tk.Description,
		}
	}

	rep := BenchReport{
		SchemaVersion: "caveman.trim2_bench.v1",
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		Mode:          *mode,
		Basis:         basis,
		Model:         *model,
		Trials:        *trials,
		BaseRef:       *baseRef,
		BaseSHA:       baseSHA,
		HeadRef:       *headRef,
		HeadSHA:       headSHA,
		CorpusSHA256:  corpusSHA,
		ExactCommand:  fmt.Sprintf("go run ./benchmarks/trim2-bench --mode %s --model %s --trials %d", *mode, *model, *trials),
		TaskCount:     len(tasks),
		ArmSummaries:  summarizeArms(arms, tasks, allResults),
		Results:       allResults,
		TaskOrder:     taskOrder,
		TaskMeta:      taskMeta,
	}

	jsonPath, mdPath, htmlPath, err := writeReportArtifacts(*outDir, rep)
	if err != nil {
		fmt.Fprintf(os.Stderr, "write artifacts: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("\n" + renderMarkdownReport(rep))
	fmt.Fprintf(os.Stderr, "\nArtifacts written:\n  JSON: %s\n  MD:   %s\n  HTML: %s\n", jsonPath, mdPath, htmlPath)
}
