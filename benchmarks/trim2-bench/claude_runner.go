package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func findClaudeBin() (string, error) {
	if p, err := exec.LookPath("claude"); err == nil {
		return p, nil
	}
	home, _ := os.UserHomeDir()
	cand := filepath.Join(home, ".local", "bin", "claude")
	if _, err := os.Stat(cand); err == nil {
		return cand, nil
	}
	return "", fmt.Errorf("claude CLI not found on PATH or ~/.local/bin/claude")
}

// claudeRunSpec describes one real Claude Code task workspace + prompt(s).
type claudeRunSpec struct {
	Files        map[string]string // relative path -> exact file content written to isolated workspace
	Sessions     []string          // 1 prompt per sequential claude -p invocation (Session 2 tests cross-session cache!)
	VerifyDisk   bool              // true for real Edit tool tasks verified by running go test / python3 on disk
	EditTarget   string            // relative path edited on disk by Claude Code
	AllowedTools string            // comma-separated Claude Code tools (default Read,Edit,mcp__caveman__caveman_retrieve)
}

func stripReadGutterText(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		if idx := strings.Index(ln, "→"); idx > 0 && idx <= 10 {
			prefix := strings.TrimSpace(ln[:idx])
			allDig := len(prefix) > 0
			for i := 0; i < len(prefix); i++ {
				if prefix[i] < '0' || prefix[i] > '9' {
					allDig = false
					break
				}
			}
			if allDig {
				out = append(out, ln[idx+len("→"):])
				continue
			}
		}
		out = append(out, ln)
	}
	return strings.Join(out, "\n")
}

func buildClaudeSpec(task BenchTask, cmOut string) claudeRunSpec {
	spec := claudeRunSpec{
		Files:        map[string]string{},
		AllowedTools: task.AllowedTools,
	}
	for k, v := range task.ExtraFiles {
		spec.Files[k] = v
	}

	if task.IsCodeMode {
		spec.Files["codemode_output.json"] = cmOut
		spec.Sessions = []string{
			"Read codemode_output.json in full using the Read tool. Return ONLY valid JSON {\"error\": \"...\", \"order_id\": <int>} with the error description and integer order id from the output.",
		}
		return spec
	}

	// Extract files from task Sessions' tool_use + tool_result pairs.
	for _, sess := range task.Sessions {
		var promptText string
		for _, turn := range sess.Turns {
			// Gather tool_use_id -> filename and latest user text.
			idToFile := map[string]string{}
			var userParts []string
			for _, msg := range turn.Messages {
				role, _ := msg["role"].(string)
				blocks, _ := msg["content"].([]any)
				for _, rb := range blocks {
					blk, _ := rb.(map[string]any)
					typ, _ := blk["type"].(string)
					switch {
					case role == "user" && typ == "text":
						t, _ := blk["text"].(string)
						if !strings.HasPrefix(strings.TrimSpace(t), "<system-reminder>") {
							userParts = append(userParts, t)
						}
					case role == "assistant" && typ == "tool_use":
						id, _ := blk["id"].(string)
						in, _ := blk["input"].(map[string]any)
						fp, _ := in["file_path"].(string)
						if fp == "" {
							fp = task.ID + ".txt"
						}
						idToFile[id] = filepath.Base(fp)
					case role == "user" && typ == "tool_result":
						id, _ := blk["tool_use_id"].(string)
						body, _ := blk["content"].(string)
						fname := idToFile[id]
						if fname == "" {
							fname = task.ID + ".txt"
						}
						// Write clean un-guttered file so Claude Code's real Read tool produces real gutters.
						if _, exists := spec.Files[fname]; !exists {
							spec.Files[fname] = stripReadGutterText(body)
						}
					}
				}
			}
			if len(userParts) > 0 {
				promptText = userParts[len(userParts)-1]
			}
		}

		// Build explicit, fair instruction telling Claude Code which file(s) to Read.
		var fileList []string
		for f := range spec.Files {
			fileList = append(fileList, f)
		}
		slices.Sort(fileList)
		filesCSV := strings.Join(fileList, ", ")
		switch task.ID {
		case "edit_go_paginate_patch":
			spec.Files["paginate.go"] = task.RawEditFile
			spec.VerifyDisk = true
			spec.EditTarget = "paginate.go"
			spec.Sessions = []string{
				"Read paginate.go using the Read tool, then use the Edit tool to fix the index out of range panic in PaginateItems. After editing, reply with ONLY JSON {\"edited\": true}.",
			}
			return spec
		case "edit_py_refund_patch":
			spec.Files["refunds.py"] = task.RawEditFile
			spec.VerifyDisk = true
			spec.EditTarget = "refunds.py"
			spec.Sessions = []string{
				"Read refunds.py using the Read tool, then use the Edit tool on issue_prorated_refund so refund_cents subtracts a 500-cent processing fee clamped to at least 0 (max(0, ...)). After editing, reply with ONLY JSON {\"edited\": true}.",
			}
			return spec
		default:
			if len(task.ClaudePrompts) > 0 {
				spec.Sessions = append([]string(nil), task.ClaudePrompts...)
				if task.DiskVerifyFn != nil {
					spec.VerifyDisk = true
				}
				return spec
			}
			if task.FailClosed {
				spec.Sessions = append(spec.Sessions, fmt.Sprintf(
					"Use the Read tool to read %s in full. %s Reply with ONLY valid JSON and no markdown prose. If any lines were elided by a proxy and you need them, call mcp__caveman__caveman_retrieve.",
					filesCSV, promptText))
			} else {
				spec.Sessions = append(spec.Sessions, fmt.Sprintf(
					"Use the Read tool on %s (read the file directly without bash/grep). %s Reply with ONLY valid JSON and no extra prose. If lines were elided and you need omitted code/lines to answer accurately, call mcp__caveman__caveman_retrieve with the handle.",
					filesCSV, promptText))
			}
		}
	}
	return spec
}

type claudeExecOutcome struct {
	ResultText     string
	InputTokens    int
	CacheWrite     int
	CacheRead      int
	OutputTokens   int
	CostUSD        float64
	RecoveryCalls  int
	ReadCalls      int
	EditCalls      int
	BashCalls      int
	NumTurns       int
	ToolTrace      []string
}

func runClaudeCLI(claudeBin, model, wsDir, mcpCfgPath, proxyAddr, prompt, allowedTools string) (claudeExecOutcome, error) {
	if allowedTools == "" {
		allowedTools = "Read,Edit,mcp__caveman__caveman_retrieve"
	}
	args := []string{
		"-p", prompt,
		"--model", model,
		"--output-format", "stream-json",
		"--verbose",
		"--setting-sources", "project",
		"--strict-mcp-config",
		"--mcp-config", mcpCfgPath,
		"--disable-slash-commands",
		"--no-session-persistence",
		"--permission-mode", "bypassPermissions",
		"--allowedTools", allowedTools,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, claudeBin, args...)
	cmd.Dir = wsDir
	// Strip any stale ANTHROPIC_API_KEY from environment so Claude Code uses its
	// logged-in OAuth session while routing 100% of traffic through caveman-proxy.
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "ANTHROPIC_API_KEY=") || strings.HasPrefix(kv, "ANTHROPIC_BASE_URL=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "ANTHROPIC_BASE_URL=http://"+proxyAddr+"/w/claude")
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return claudeExecOutcome{}, fmt.Errorf("claude exit: %w (stderr: %s | stdout tail: %s)", err, headStr(stderr.String(), 250), headStr(stdout.String(), 250))
	}

	var out claudeExecOutcome
	sc := bufio.NewScanner(bytes.NewReader(stdout.Bytes()))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	gotResult := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch ev["type"] {
		case "assistant":
			msg, _ := ev["message"].(map[string]any)
			content, _ := msg["content"].([]any)
			for _, rb := range content {
				blk, _ := rb.(map[string]any)
				if blk["type"] == "tool_use" {
					name, _ := blk["name"].(string)
					inRaw, _ := json.Marshal(blk["input"])
					out.ToolTrace = append(out.ToolTrace, fmt.Sprintf("%s(%s)", name, headStr(string(inRaw), 90)))
					switch {
					case strings.Contains(name, "caveman_retrieve"):
						out.RecoveryCalls++
					case name == "Read":
						out.ReadCalls++
					case name == "Edit":
						out.EditCalls++
					case name == "Bash":
						out.BashCalls++
					}
				}
			}
		case "result":
			if isErr, _ := ev["is_error"].(bool); isErr {
				return out, fmt.Errorf("claude returned is_error=true: %v", ev["result"])
			}
			out.ResultText, _ = ev["result"].(string)
			if nt, ok := ev["num_turns"].(float64); ok {
				out.NumTurns = int(nt)
			}
			if tc, ok := ev["total_cost_usd"].(float64); ok {
				out.CostUSD = tc
			}
			if mu, ok := ev["modelUsage"].(map[string]any); ok && len(mu) > 0 {
				for _, rv := range mu {
					m, _ := rv.(map[string]any)
					out.InputTokens += jsonInt(m["inputTokens"])
					out.CacheWrite += jsonInt(m["cacheCreationInputTokens"])
					out.CacheRead += jsonInt(m["cacheReadInputTokens"])
					out.OutputTokens += jsonInt(m["outputTokens"])
				}
			} else if u, ok := ev["usage"].(map[string]any); ok {
				out.InputTokens = jsonInt(u["input_tokens"])
				out.CacheWrite = jsonInt(u["cache_creation_input_tokens"])
				out.CacheRead = jsonInt(u["cache_read_input_tokens"])
				out.OutputTokens = jsonInt(u["output_tokens"])
			}
			gotResult = true
		}
	}
	if !gotResult {
		return out, fmt.Errorf("no result event found in claude stream-json output")
	}
	return out, nil
}

func jsonInt(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	}
	return 0
}

func (p *runningProxy) queryProxyStats() (reqs, compressedReqs, tokBefore, tokAfter, busts int) {
	db, err := sql.Open("sqlite", filepath.Join(p.homeDir, "caveman.db"))
	if err != nil {
		return
	}
	defer db.Close()
	_ = db.QueryRow(`SELECT
		COUNT(*),
		COALESCE(SUM(CASE WHEN compression_tokens_after < compression_tokens_before AND compression_tokens_before > 0 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(compression_tokens_before), 0),
		COALESCE(SUM(compression_tokens_after), 0),
		COALESCE(SUM(CASE WHEN cache_bust_cause = 'caveman' THEN 1 ELSE 0 END), 0)
		FROM requests`).Scan(&reqs, &compressedReqs, &tokBefore, &tokAfter, &busts)
	return
}

func (p *runningProxy) dumpRecentTransformRows(limit int) []string {
	db, err := sql.Open("sqlite", filepath.Join(p.homeDir, "caveman.db"))
	if err != nil {
		return nil
	}
	defer db.Close()
	rows, err := db.Query(`SELECT id, compression_tokens_before, compression_tokens_after, COALESCE(transform_trace,''), COALESCE(recovery_handle,'') FROM requests ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, b, a int
		var trace, h string
		if rows.Scan(&id, &b, &a, &trace, &h) == nil {
			out = append(out, fmt.Sprintf("req#%d %d->%d trace=%s ccr=%s", id, b, a, trace, h))
		}
	}
	return out
}

// runAllClaudeArms starts all 4 real caveman-proxy binaries upfront, warms the
// Anthropic system-prompt cache once so Arm 1 never pays an unfair cold-cache
// penalty, and runs each task across all 4 arms in alternating rotated order.
func runAllClaudeArms(arms []ArmSpec, tasks []BenchTask, model string, trials int, trace bool) ([]TaskArmResult, error) {
	claudeBin, err := findClaudeBin()
	if err != nil {
		return nil, err
	}

	type liveArm struct {
		spec       ArmSpec
		px         *runningProxy
		mcpCfgPath string
	}
	live := make([]*liveArm, len(arms))
	defer func() {
		for _, la := range live {
			if la != nil && la.px != nil {
				la.px.stop()
			}
		}
	}()
	for i, arm := range arms {
		px, err := startProxy(arm.BinPath, arm.Mode, arm.TrimLevel, "https://api.anthropic.com", false)
		if err != nil {
			return nil, fmt.Errorf("start proxy for %s: %w", arm.Name, err)
		}
		mcpCfgPath := filepath.Join(px.homeDir, "mcp-config.json")
		mcpCfg, _ := json.Marshal(map[string]any{
			"mcpServers": map[string]any{
				"caveman": map[string]any{
					"command": arm.MCPBinPath,
					"args":    []string{},
					"env": map[string]string{
						"CAVEMAN_CCR_DB": filepath.Join(px.homeDir, "ccr.db"),
					},
				},
			},
		})
		if err := os.WriteFile(mcpCfgPath, mcpCfg, 0o600); err != nil {
			return nil, err
		}
		live[i] = &liveArm{spec: arm, px: px, mcpCfgPath: mcpCfgPath}
	}

	// Warm Anthropic's 5-minute system-prompt + tool-catalog prompt cache once
	// before measured trials so the first arm does not absorb cold cache-write cost.
	warmDir, err := os.MkdirTemp("", "trim2-claude-warm-*")
	if err == nil {
		fmt.Fprintf(os.Stderr, "\n=== Warming Anthropic system-prompt cache (unmeasured) ===\n")
		_, _ = runClaudeCLI(claudeBin, model, warmDir, live[0].mcpCfgPath, live[0].px.addr, "Reply with only OK.", "Read,Edit,mcp__caveman__caveman_retrieve")
		_ = os.RemoveAll(warmDir)
	}

	var results []TaskArmResult
	for trial := 1; trial <= trials; trial++ {
		for ti, task := range tasks {
			fmt.Fprintf(os.Stderr, "\n--- Task [%d/%d] %s (trial %d/%d) ---\n", ti+1, len(tasks), task.ID, trial, trials)
			// Alternate arm execution order on odd/even tasks to eliminate ordering bias.
			order := make([]int, len(live))
			for i := range live {
				order[i] = i
			}
			if ti%2 == 1 {
				for l, r := 0, len(order)-1; l < r; l, r = l+1, r-1 {
					order[l], order[r] = order[r], order[l]
				}
			}
			for _, idx := range order {
				la := live[idx]
				arm := la.spec
				start := time.Now()
				res := TaskArmResult{
					TaskID:     task.ID,
					Category:   task.Category,
					Shape:      task.Shape,
					FailClosed: task.FailClosed,
					Arm:        arm.Name,
				}

				var cmOut string
				if task.IsCodeMode {
					if arm.Name == "direct" {
						rawEnv, _ := json.Marshal(map[string]any{"result": task.CodeModeLog, "tool_calls": 1})
						cmOut = string(rawEnv)
					} else {
						cmOut, _, err = arm.CodeModeFn(task.CodeModeLog)
						if err != nil {
							res.FailureReason = err.Error()
							results = append(results, res)
							continue
						}
					}
				}

				spec := buildClaudeSpec(task, cmOut)
				wsDir, err := os.MkdirTemp("", "trim2-claude-ws-*")
				if err != nil {
					res.FailureReason = err.Error()
					results = append(results, res)
					continue
				}
				for rel, content := range spec.Files {
					dst := filepath.Join(wsDir, rel)
					_ = os.MkdirAll(filepath.Dir(dst), 0o755)
					_ = os.WriteFile(dst, []byte(content), 0o600)
				}

				var lastText string
				var runErr error
				var toolTraces []string
				for si, prompt := range spec.Sessions {
					out, cerr := runClaudeCLI(claudeBin, model, wsDir, la.mcpCfgPath, la.px.addr, prompt, spec.AllowedTools)
					if cerr != nil {
						runErr = fmt.Errorf("session %d: %w", si+1, cerr)
						break
					}
					res.ProviderInputTokens += out.InputTokens
					res.ProviderCacheWrite += out.CacheWrite
					res.ProviderCacheRead += out.CacheRead
					res.ProviderOutputTokens += out.OutputTokens
					res.CostUSD += out.CostUSD
					res.RecoveryCalls += out.RecoveryCalls
					toolTraces = append(toolTraces, out.ToolTrace...)
					lastText = out.ResultText
				}

				res.TotalInputEquivalent = res.ProviderInputTokens + res.ProviderCacheWrite + res.ProviderCacheRead
				res.LatencyMS = time.Since(start).Milliseconds()

				if runErr != nil {
					res.Passed = false
					res.FailureReason = runErr.Error()
				} else if task.DiskVerifyFn != nil {
					ok, reason := task.DiskVerifyFn(wsDir)
					res.Passed = ok
					if !ok {
						res.FailureReason = reason
					} else if len(task.LiveGrader.FieldChecks) > 0 {
						// Also verify any explicit non-trivial JSON oracle fields (e.g. Data Science segment / OpenAPI endpoint).
						hasSubstantive := false
						for _, fc := range task.LiveGrader.FieldChecks {
							if fc.Field != "edited" && fc.Field != "fixed" && fc.Field != "passed" {
								hasSubstantive = true
								break
							}
						}
						if hasSubstantive {
							ok2, reason2 := gradeLiveAnswer(task, lastText)
							if !ok2 {
								res.Passed = false
								res.FailureReason = reason2 + " | reply=" + headStr(lastText, 160)
							}
						}
					}
				} else if spec.VerifyDisk {
					ok, reason := gradeEditedFileOnDisk(task, filepath.Join(wsDir, spec.EditTarget))
					res.Passed = ok
					if !ok {
						res.FailureReason = reason
					}
				} else {
					ok, reason := gradeLiveAnswer(task, lastText)
					res.Passed = ok
					if !ok {
						res.FailureReason = reason + " | reply=" + headStr(lastText, 160)
					}
				}
				_ = os.RemoveAll(wsDir)

				fmt.Fprintf(os.Stderr, "  [claude %-14s] pass=%-5v in=%6d (cw=%6d cr=%6d) out=%4d rec=%d $%.4f (%5dms) %s\n",
					arm.Name, res.Passed, res.TotalInputEquivalent,
					res.ProviderCacheWrite, res.ProviderCacheRead, res.ProviderOutputTokens,
					res.RecoveryCalls, res.CostUSD, res.LatencyMS, res.FailureReason)
				if trace && (res.RecoveryCalls > 0 || !res.Passed) {
					time.Sleep(150 * time.Millisecond)
					fmt.Fprintf(os.Stderr, "    tools: %s\n", strings.Join(toolTraces, " -> "))
					for _, row := range la.px.dumpRecentTransformRows(4) {
						fmt.Fprintf(os.Stderr, "    proxy: %s\n", row)
					}
				}
				results = append(results, res)
			}
		}
	}

	time.Sleep(400 * time.Millisecond)
	for _, la := range live {
		reqs, compReqs, tb, ta, busts := la.px.queryProxyStats()
		fmt.Fprintf(os.Stderr, "  [proxy stats %-14s] requests=%d compressed=%d proxy_tok=%d->%d caveman_cache_busts=%d\n",
			la.spec.Name, reqs, compReqs, tb, ta, busts)
		if busts > 0 {
			for i := range results {
				if results[i].Arm == la.spec.Name {
					results[i].CacheBusts = busts
					break
				}
			}
		}
	}
	return results, nil
}

func gradeEditedFileOnDisk(task BenchTask, editedPath string) (bool, string) {
	raw, err := os.ReadFile(editedPath)
	if err != nil {
		return false, fmt.Sprintf("read edited file: %v", err)
	}
	if string(raw) == task.RawEditFile {
		return false, "file on disk was not modified by Edit tool"
	}
	tmpDir, err := os.MkdirTemp("", "trim2-disk-grade-*")
	if err != nil {
		return false, err.Error()
	}
	defer os.RemoveAll(tmpDir)

	switch task.EditLang {
	case "go":
		_ = os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module editcheck\n\ngo 1.23\n"), 0o600)
		_ = os.WriteFile(filepath.Join(tmpDir, "service.go"), raw, 0o600)
		_ = os.WriteFile(filepath.Join(tmpDir, "service_test.go"), []byte(task.EditTestCode), 0o600)
		cmd := exec.Command("go", "test", "./...")
		cmd.Dir = tmpDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			return false, fmt.Sprintf("go test failed on edited file: %s", headStr(string(out), 220))
		}
		return true, "real Edit applied & go test passed"
	case "python":
		script := string(raw) + "\n" + task.EditTestCode
		p := filepath.Join(tmpDir, "check.py")
		_ = os.WriteFile(p, []byte(script), 0o600)
		cmd := exec.Command("python3", p)
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "PY_EDIT_OK") {
			return false, fmt.Sprintf("python3 failed on edited file: %s", headStr(string(out), 220))
		}
		return true, "real Edit applied & python3 assertions passed"
	default:
		return false, "unsupported edit lang"
	}
}
