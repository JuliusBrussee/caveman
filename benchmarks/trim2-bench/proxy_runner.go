package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/JuliusBrussee/caveman/engine/ccr"
	"github.com/JuliusBrussee/caveman/engine/tokens"
	_ "modernc.org/sqlite"
)

type ArmSpec struct {
	Name       string
	Label      string
	GitRef     string // resolved SHA
	BinPath    string
	MCPBinPath string
	CodeModeFn func(rawLog string) (string, string, error) // returns (toolOutputJSON, recoveryHandle, err)
	Mode       string                                      // "record" or "compress"
	TrimLevel  string                                      // "off", "conservative", "balanced", "smart_max", "aggressive", "max"
}

type TaskArmResult struct {
	TaskID               string  `json:"task_id"`
	Category             string  `json:"category"`
	Shape                string  `json:"shape"`
	FailClosed           bool    `json:"fail_closed,omitempty"`
	Arm                  string  `json:"arm"`
	Passed               bool    `json:"passed"`
	FailureReason        string  `json:"failure_reason,omitempty"`
	OfflineTokens        int     `json:"offline_o200k_tokens,omitempty"`
	ProviderInputTokens  int     `json:"provider_input_tokens,omitempty"`
	ProviderCacheWrite   int     `json:"provider_cache_write_tokens,omitempty"`
	ProviderCacheRead    int     `json:"provider_cache_read_tokens,omitempty"`
	ProviderOutputTokens int     `json:"provider_output_tokens,omitempty"`
	TotalInputEquivalent int     `json:"total_input_tokens"`
	CostUSD              float64 `json:"cost_usd,omitempty"`
	RecoveryCalls        int     `json:"recovery_calls"`
	CacheBusts           int     `json:"cache_busts"`
	CrossSessionPoisoned bool    `json:"cross_session_poisoned,omitempty"`
	CCRRecoveredExact    bool    `json:"ccr_recovered_exact,omitempty"`
	LatencyMS            int64   `json:"latency_ms"`
}

// buildProxyForRef compiles proxy/cmd/caveman-proxy and a tiny codemode probe
// from any git ref (using a temporary detached worktree when ref != "HEAD") so
// before/after arms run genuine compiled binaries from each commit.
func buildProxyForRef(repoRoot, ref, outDir string) (proxyBin, mcpBin, codemodeBin, sha string, err error) {
	out, err := exec.Command("git", "-C", repoRoot, "rev-parse", "--short=8", ref).CombinedOutput()
	if err != nil {
		return "", "", "", "", fmt.Errorf("git rev-parse %s: %w (%s)", ref, err, string(out))
	}
	sha = strings.TrimSpace(string(out))

	buildDir := repoRoot
	if ref != "HEAD" && ref != "" {
		wtDir := filepath.Join(outDir, "wt-"+sha)
		_ = exec.Command("git", "-C", repoRoot, "worktree", "remove", "--force", wtDir).Run()
		cmd := exec.Command("git", "-C", repoRoot, "worktree", "add", "--detach", wtDir, sha)
		if wout, werr := cmd.CombinedOutput(); werr != nil {
			return "", "", "", "", fmt.Errorf("git worktree add %s: %w (%s)", sha, werr, string(wout))
		}
		defer func() {
			_ = exec.Command("git", "-C", repoRoot, "worktree", "remove", "--force", wtDir).Run()
		}()
		buildDir = wtDir
	}

	proxyBin = filepath.Join(outDir, "caveman-proxy-"+sha)
	cmd := exec.Command("go", "build", "-o", proxyBin, "./proxy/cmd/caveman-proxy")
	cmd.Dir = buildDir
	if bout, berr := cmd.CombinedOutput(); berr != nil {
		return "", "", "", "", fmt.Errorf("go build caveman-proxy@%s: %w\n%s", sha, berr, string(bout))
	}

	mcpBin = filepath.Join(outDir, "caveman-mcp-"+sha)
	mcmd := exec.Command("go", "build", "-o", mcpBin, "./mcp/cmd/caveman-mcp")
	mcmd.Dir = buildDir
	if mout, merr := mcmd.CombinedOutput(); merr != nil {
		return "", "", "", "", fmt.Errorf("go build caveman-mcp@%s: %w\n%s", sha, merr, string(mout))
	}

	// Build tiny codemode probe binary inside buildDir so Task 16 runs the EXACT
	// mcp/codemode code from both base-ref and head-ref.
	probeDir := filepath.Join(buildDir, "mcp", "codemode", "_benchprobe_tmp")
	if err := os.MkdirAll(probeDir, 0o755); err != nil {
		return "", "", "", "", err
	}
	defer os.RemoveAll(probeDir)
	probeSrc := `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/JuliusBrussee/caveman/engine/ccr"
	"github.com/JuliusBrussee/caveman/mcp/codemode"
)

func main() {
	rawLog, _ := io.ReadAll(os.Stdin)
	store, err := ccr.OpenMemory()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer store.Close()
	up := codemode.NewInProcessUpstream("logs")
	up.Register(codemode.ToolSpec{Name: "get_logs", Description: "Fetch CI logs"}, func(_ context.Context, _ map[string]any) (any, error) {
		return string(rawLog), nil
	})
	gw := codemode.NewGateway(store, nil, nil)
	if err := gw.AddUpstream(context.Background(), up); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, tl := range gw.Tools() {
		if tl.Name == "codemode_execute" {
			args, _ := json.Marshal(map[string]any{
				"steps": []map[string]any{{"id": "s1", "op": "call", "tool": "logs.get_logs"}},
			})
			res := tl.Handler(args)
			if len(res.Content) > 0 {
				fmt.Print(res.Content[0].Text)
			}
			return
		}
	}
	os.Exit(2)
}
`
	if err := os.WriteFile(filepath.Join(probeDir, "main.go"), []byte(probeSrc), 0o600); err != nil {
		return "", "", "", "", err
	}
	codemodeBin = filepath.Join(outDir, "codemode-probe-"+sha)
	cmCmd := exec.Command("go", "build", "-o", codemodeBin, "./mcp/codemode/_benchprobe_tmp")
	cmCmd.Dir = buildDir
	if cout, cerr := cmCmd.CombinedOutput(); cerr != nil {
		return "", "", "", "", fmt.Errorf("go build codemode-probe@%s: %w\n%s", sha, cerr, string(cout))
	}
	return proxyBin, mcpBin, codemodeBin, sha, nil
}

func runCodeModeProbe(binPath, rawLog string) (string, error) {
	cmd := exec.Command(binPath)
	cmd.Stdin = strings.NewReader(rawLog)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("codemode probe failed: %w (%s)", err, errBuf.String())
	}
	return out.String(), nil
}

type runningProxy struct {
	cmd     *exec.Cmd
	homeDir string
	addr    string
	logBuf  *bytes.Buffer
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

func startProxy(binPath, mode, trimLevel, anthropicBaseURL string, allowLoopback bool) (*runningProxy, error) {
	homeDir, err := os.MkdirTemp("", "trim2-bench-home-*")
	if err != nil {
		return nil, err
	}
	port, err := freePort()
	if err != nil {
		_ = os.RemoveAll(homeDir)
		return nil, err
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	yamlCfg := fmt.Sprintf(`mode: %s
listen: %q
savings_profile: standard
trim_level: %s
epoch_compact: "off"
toolschema_strip: "off"
providers:
  anthropic:
    base_url: %q
`, mode, addr, trimLevel, anthropicBaseURL)
	if err := os.WriteFile(filepath.Join(homeDir, "caveman.yaml"), []byte(yamlCfg), 0o600); err != nil {
		_ = os.RemoveAll(homeDir)
		return nil, err
	}

	var logBuf bytes.Buffer
	cmd := exec.Command(binPath, "serve")
	env := append(os.Environ(),
		"CAVEMAN_HOME="+homeDir,
		"CAVEMAN_RECOVERY=mcp",
		"CAVEMAN_CACHE_WARM=off",
	)
	if allowLoopback {
		env = append(env, "CAVE_SSRF_ALLOWLIST=127.0.0.1")
	}
	cmd.Env = env
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(homeDir)
		return nil, fmt.Errorf("start %s: %w", binPath, err)
	}

	// Wait up to 8s for proxy listener to accept TCP connections.
	deadline := time.Now().Add(8 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		conn, derr := net.DialTimeout("tcp", addr, 150*time.Millisecond)
		if derr == nil {
			_ = conn.Close()
			ready = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = os.RemoveAll(homeDir)
		return nil, fmt.Errorf("proxy %s did not listen on %s:\n%s", binPath, addr, logBuf.String())
	}
	return &runningProxy{cmd: cmd, homeDir: homeDir, addr: addr, logBuf: &logBuf}, nil
}

func (p *runningProxy) stop() {
	if p == nil || p.cmd == nil {
		return
	}
	_ = p.cmd.Process.Signal(os.Interrupt)
	done := make(chan error, 1)
	go func() { done <- p.cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = p.cmd.Process.Kill()
		<-done
	}
	_ = os.RemoveAll(p.homeDir)
}

func (p *runningProxy) retrieveCCR(handle string) ([]byte, error) {
	st, err := ccr.Open(filepath.Join(p.homeDir, "ccr.db"))
	if err != nil {
		return nil, err
	}
	defer st.Close()
	return st.Get(handle)
}

func (p *runningProxy) countCacheBusts() int {
	db, err := sql.Open("sqlite", filepath.Join(p.homeDir, "caveman.db"))
	if err != nil {
		return 0
	}
	defer db.Close()
	var n int
	_ = db.QueryRow(`SELECT COALESCE(SUM(CASE WHEN cache_bust_cause = 'caveman' THEN 1 ELSE 0 END), 0) FROM requests`).Scan(&n)
	return n
}

var ccrHandleRe = regexp.MustCompile(`<<ccr:([^>\s]+)>>`)

func extractToolResultStrings(reqBody []byte, msgIdx int) []string {
	var m map[string]any
	if json.Unmarshal(reqBody, &m) != nil {
		return nil
	}
	msgs, _ := m["messages"].([]any)
	if msgIdx < 0 || msgIdx >= len(msgs) {
		return nil
	}
	msg, _ := msgs[msgIdx].(map[string]any)
	blocks, _ := msg["content"].([]any)
	var out []string
	for _, rawBlk := range blocks {
		blk, _ := rawBlk.(map[string]any)
		if blk["type"] != "tool_result" {
			continue
		}
		if s, ok := blk["content"].(string); ok {
			out = append(out, s)
		} else if sub, ok := blk["content"].([]any); ok {
			for _, rs := range sub {
				sb, _ := rs.(map[string]any)
				if s, ok := sb["text"].(string); ok {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

func postAnthropic(client *http.Client, proxyAddr, apiKey, sessionID string, payload map[string]any) ([]byte, int, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+proxyAddr+"/anthropic/v1/messages", bytes.NewReader(raw))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("x-cave-session", sessionID)
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return body, resp.StatusCode, nil
}

// runOfflineArm drives every task through the real caveman-proxy binary backed
// by a local mock Anthropic server, inspecting exact upstream wire bytes.
func runOfflineArm(arm ArmSpec, tasks []BenchTask, model string) ([]TaskArmResult, error) {
	var mu sync.Mutex
	var captured [][]byte
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		captured = append(captured, raw)
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_mock","type":"message","role":"assistant","model":"`+model+`","content":[{"type":"text","text":"{}"}],"usage":{"input_tokens":100,"output_tokens":10}}`)
	}))
	defer mockUpstream.Close()

	px, err := startProxy(arm.BinPath, arm.Mode, arm.TrimLevel, mockUpstream.URL, true)
	if err != nil {
		return nil, err
	}
	defer px.stop()

	tok := tokens.Default()
	client := &http.Client{Timeout: 60 * time.Second}
	results := make([]TaskArmResult, 0, len(tasks))

	for _, task := range tasks {
		start := time.Now()
		res := TaskArmResult{
			TaskID:     task.ID,
			Category:   task.Category,
			Shape:      task.Shape,
			FailClosed: task.FailClosed,
			Arm:        arm.Name,
			Passed:     true,
		}

		// Task 16 (Code Mode MCP): run the arm's actual codemode probe directly!
		if task.IsCodeMode {
			var cmOut string
			if arm.Name == "direct" {
				rawEnv, _ := json.Marshal(map[string]any{"result": task.CodeModeLog, "tool_calls": 1})
				cmOut = string(rawEnv)
			} else {
				cmOut, _, err = arm.CodeModeFn(task.CodeModeLog)
				if err != nil {
					res.Passed = false
					res.FailureReason = err.Error()
					results = append(results, res)
					continue
				}
			}
			res.OfflineTokens = tok.Count([]byte(cmOut))
			res.TotalInputEquivalent = res.OfflineTokens
			res.LatencyMS = time.Since(start).Milliseconds()
			if task.OfflineChecks.MustValidJSON && !json.Valid([]byte(cmOut)) {
				res.Passed = false
				res.FailureReason = "codemode output is not valid JSON"
			}
			for _, nd := range task.OfflineChecks.MustContain {
				if !strings.Contains(cmOut, nd) {
					res.Passed = false
					res.FailureReason = fmt.Sprintf("missing needle %q", nd)
					break
				}
			}
			results = append(results, res)
			continue
		}

		var sessToolOutputs [][]string
		var origToolOutputs []string
		for _, sess := range task.Sessions {
			var prevTurnTR []string
			for _, turn := range sess.Turns {
				if turn.ToolResultMsgIdx >= 0 {
					rawTurn, _ := json.Marshal(map[string]any{"messages": turn.Messages})
					origToolOutputs = extractToolResultStrings(rawTurn, turn.ToolResultMsgIdx)
				}
				payload := map[string]any{
					"model":      model,
					"max_tokens": 256,
					"messages":   turn.Messages,
				}
				mu.Lock()
				beforeLen := len(captured)
				mu.Unlock()
				respBody, code, perr := postAnthropic(client, px.addr, "sk-ant-mock-offline-key", sess.SessionID, payload)
				if perr != nil || code != http.StatusOK {
					res.Passed = false
					res.FailureReason = fmt.Sprintf("proxy HTTP %d: %v (%s)", code, perr, string(respBody))
					break
				}
				mu.Lock()
				var wireBody []byte
				if len(captured) > beforeLen {
					wireBody = captured[len(captured)-1]
				}
				mu.Unlock()
				if len(wireBody) == 0 {
					res.Passed = false
					res.FailureReason = "no upstream request captured"
					break
				}
				res.OfflineTokens += tok.Count(wireBody)
				curTR := extractToolResultStrings(wireBody, turn.ToolResultMsgIdx)
				if turn.ExpectFrozenMsgIdx >= 0 && len(prevTurnTR) > 0 {
					frozenTR := extractToolResultStrings(wireBody, turn.ExpectFrozenMsgIdx)
					if !slices.Equal(frozenTR, prevTurnTR) {
						res.CacheBusts++
						res.Passed = false
						res.FailureReason = "prefix cache bust: frozen turn tool_result drifted on follow-up turn"
					}
				}
				prevTurnTR = curTR
			}
			sessToolOutputs = append(sessToolOutputs, prevTurnTR)
		}
		res.TotalInputEquivalent = res.OfflineTokens
		res.LatencyMS = time.Since(start).Milliseconds()

		// Inspect the final session's tool_result strings against offline checks.
		if res.Passed && len(sessToolOutputs) > 0 {
			finalTR := sessToolOutputs[len(sessToolOutputs)-1]
			joined := strings.Join(finalTR, "\n")

			// Verify cross-session isolation (Session 2 must NOT replay Session 1).
			if task.OfflineChecks.NoCrossPoison && len(sessToolOutputs) >= 2 && arm.Name != "direct" {
				if slices.Equal(sessToolOutputs[0], sessToolOutputs[1]) {
					res.CrossSessionPoisoned = true
					res.Passed = false
					res.FailureReason = "cross-session PrefixCache poisoning: Session 2 replayed Session 1's trimmed block"
				}
			}
			// Verify valid JSON on first tool_result if required.
			if task.OfflineChecks.MustValidJSON && len(finalTR) > 0 {
				// Strip trailing <<ccr:...>> marker that gateway attaches outside body if present.
				candidate := strings.TrimSpace(ccrHandleRe.ReplaceAllString(finalTR[0], ""))
				if !json.Valid([]byte(candidate)) {
					res.Passed = false
					res.FailureReason = "tool_result JSON corrupted"
				}
			}
			// Verify verbatim fail-closed control.
			if task.OfflineChecks.ExpectVerbatim && len(finalTR) > 0 && len(origToolOutputs) > 0 {
				if finalTR[0] != origToolOutputs[0] {
					res.Passed = false
					res.FailureReason = fmt.Sprintf("fail-closed exhaustive review altered file (%d -> %d bytes)", len(origToolOutputs[0]), len(finalTR[0]))
				}
			}
			// Verify critical needles & Edit hunk contiguity.
			for _, nd := range task.OfflineChecks.MustContain {
				if !strings.Contains(joined, nd) {
					res.Passed = false
					if res.FailureReason == "" {
						res.FailureReason = fmt.Sprintf("dropped critical needle %q", nd)
					}
					break
				}
			}
			if res.Passed && task.OfflineChecks.EditHunk != "" && !strings.Contains(joined, task.OfflineChecks.EditHunk) {
				res.Passed = false
				res.FailureReason = "broken Edit hunk contiguity"
			}
			// Verify byte-exact CCR recovery whenever a <<ccr:...>> handle was emitted.
			if m := ccrHandleRe.FindStringSubmatch(joined); len(m) == 2 {
				if recovered, rerr := px.retrieveCCR(m[1]); rerr == nil && len(origToolOutputs) > 0 && slices.Contains(origToolOutputs, string(recovered)) {
					res.CCRRecoveredExact = true
				}
			}
		}
		results = append(results, res)
	}
	return results, nil
}

// modelPricing holds Anthropic official list prices per million tokens (USD).
type modelPricing struct {
	InputPerM      float64
	CacheWritePerM float64
	CacheReadPerM  float64
	OutputPerM     float64
}

func pricingForModel(model string) modelPricing {
	low := strings.ToLower(model)
	switch {
	case strings.Contains(low, "haiku"):
		return modelPricing{InputPerM: 1.00, CacheWritePerM: 1.25, CacheReadPerM: 0.10, OutputPerM: 5.00}
	case strings.Contains(low, "opus"):
		return modelPricing{InputPerM: 15.00, CacheWritePerM: 18.75, CacheReadPerM: 1.50, OutputPerM: 75.00}
	default: // claude-sonnet-4-6 / sonnet-4-5
		return modelPricing{InputPerM: 3.00, CacheWritePerM: 3.75, CacheReadPerM: 0.30, OutputPerM: 15.00}
	}
}

func calcCostUSD(p modelPricing, inTok, cwTok, crTok, outTok int) float64 {
	return (float64(inTok)*p.InputPerM +
		float64(cwTok)*p.CacheWritePerM +
		float64(crTok)*p.CacheReadPerM +
		float64(outTok)*p.OutputPerM) / 1_000_000.0
}

var cavemanRetrieveToolDef = map[string]any{
	"name":        "caveman_retrieve",
	"description": "Retrieve the exact original uncompressed bytes for a Caveman Context Recovery handle (`<<ccr:HANDLE>>` or `recovery_handle`) when elided lines are required to answer accurately or make an exact edit.",
	"input_schema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"recovery_handle": map[string]any{
				"type":        "string",
				"description": "The recovery handle ID (without <<ccr: >> wrapper).",
			},
		},
		"required": []string{"recovery_handle"},
	},
}

const liveSystemPrompt = `You are a precise software engineering agent running in a benchmark harness.
- Follow the user's exact JSON output format strictly. Return ONLY valid JSON with the requested keys.
- If a tool result was elided (shows "… N lines …", "caveman: body elided", or a "<<ccr:HANDLE>>" / "recovery_handle") AND you need omitted lines to answer accurately or construct an exact Edit patch, call the caveman_retrieve tool with the recovery handle. Do not guess omitted code or counts.
- If all required information is already visible in the tool result, answer directly without calling caveman_retrieve.`

// runLiveArm drives every task through the real caveman-proxy binary to the
// real Anthropic Messages API with a live caveman_retrieve tool loop, counting
// every provider-reported token (including recovery follow-up turns!).
func runLiveArm(arm ArmSpec, tasks []BenchTask, model, apiKey string, trials int) ([]TaskArmResult, error) {
	px, err := startProxy(arm.BinPath, arm.Mode, arm.TrimLevel, "https://api.anthropic.com", false)
	if err != nil {
		return nil, err
	}
	defer px.stop()

	price := pricingForModel(model)
	client := &http.Client{Timeout: 180 * time.Second}
	results := make([]TaskArmResult, 0, len(tasks)*trials)

	for trial := 1; trial <= trials; trial++ {
		for _, task := range tasks {
			start := time.Now()
			res := TaskArmResult{
				TaskID:     task.ID,
				Category:   task.Category,
				Shape:      task.Shape,
				FailClosed: task.FailClosed,
				Arm:        arm.Name,
			}

			// Prepare sessions (for Task 16 codemode, replace tool_result with real codemode output).
			sessions := task.Sessions
			if task.IsCodeMode {
				var cmOut string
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
				sessions = singleBashSession(fmt.Sprintf("s-cm-t%d", trial), "From this codemode_execute JSON output, return ONLY JSON {\"error\": \"...\", \"order_id\": <int>}.", "codemode_execute(logs.get_logs)", cmOut)
			}

			var finalReply string
			var runErr error
			for si, sess := range sessions {
				sessID := fmt.Sprintf("%s-%s-t%d", arm.Name, sess.SessionID, trial)
				for ti, turn := range sess.Turns {
					// Deep-copy messages so recovery rounds can append cleanly.
					rawMsgs, _ := json.Marshal(turn.Messages)
					var msgs []map[string]any
					_ = json.Unmarshal(rawMsgs, &msgs)

					// Allow up to 3 tool rounds (initial + up to 2 caveman_retrieve calls).
					for round := 0; round < 3; round++ {
						payload := map[string]any{
							"model":       model,
							"max_tokens":  1024,
							"temperature": 0,
							"system":      []any{map[string]any{"type": "text", "text": liveSystemPrompt, "cache_control": map[string]any{"type": "ephemeral"}}},
							"tools":       []any{cavemanRetrieveToolDef},
							"messages":    msgs,
						}
						respBody, code, perr := postAnthropicWithRetry(client, px.addr, apiKey, sessID, payload)
						if perr != nil || code != http.StatusOK {
							runErr = fmt.Errorf("s%d/t%d/r%d HTTP %d: %v (%s)", si, ti, round, code, perr, headStr(string(respBody), 300))
							break
						}
						var apiResp struct {
							Content []struct {
								Type  string         `json:"type"`
								Text  string         `json:"text"`
								ID    string         `json:"id"`
								Name  string         `json:"name"`
								Input map[string]any `json:"input"`
							} `json:"content"`
							StopReason string `json:"stop_reason"`
							Usage      struct {
								InputTokens              int `json:"input_tokens"`
								CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
								CacheReadInputTokens     int `json:"cache_read_input_tokens"`
								OutputTokens             int `json:"output_tokens"`
							} `json:"usage"`
						}
						if err := json.Unmarshal(respBody, &apiResp); err != nil {
							runErr = fmt.Errorf("decode Anthropic response: %w", err)
							break
						}
						res.ProviderInputTokens += apiResp.Usage.InputTokens
						res.ProviderCacheWrite += apiResp.Usage.CacheCreationInputTokens
						res.ProviderCacheRead += apiResp.Usage.CacheReadInputTokens
						res.ProviderOutputTokens += apiResp.Usage.OutputTokens

						// Collect text and any caveman_retrieve tool_use calls.
						var texts []string
						var toolResults []any
						var assistantBlocks []any
						for _, blk := range apiResp.Content {
							switch blk.Type {
							case "text":
								texts = append(texts, blk.Text)
								assistantBlocks = append(assistantBlocks, map[string]any{"type": "text", "text": blk.Text})
							case "tool_use":
								assistantBlocks = append(assistantBlocks, map[string]any{"type": "tool_use", "id": blk.ID, "name": blk.Name, "input": blk.Input})
								if blk.Name == "caveman_retrieve" {
									res.RecoveryCalls++
									handle, _ := blk.Input["recovery_handle"].(string)
									handle = strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(handle), ">>"), "<<ccr:")
									recovered, rerr := px.retrieveCCR(handle)
									content := string(recovered)
									if rerr != nil {
										content = fmt.Sprintf("recovery error for handle %q: %v", handle, rerr)
									} else {
										res.CCRRecoveredExact = true
									}
									toolResults = append(toolResults, map[string]any{
										"type":        "tool_result",
										"tool_use_id": blk.ID,
										"content":     content,
									})
								}
							}
						}
						finalReply = strings.Join(texts, "\n")
						if len(toolResults) == 0 {
							break
						}
						// Append assistant tool_use + user tool_result for the recovery turn!
						msgs = append(msgs,
							map[string]any{"role": "assistant", "content": assistantBlocks},
							map[string]any{"role": "user", "content": toolResults},
						)
					}
					if runErr != nil {
						break
					}
				}
				if runErr != nil {
					break
				}
			}

			res.TotalInputEquivalent = res.ProviderInputTokens + res.ProviderCacheWrite + res.ProviderCacheRead
			res.CostUSD = calcCostUSD(price, res.ProviderInputTokens, res.ProviderCacheWrite, res.ProviderCacheRead, res.ProviderOutputTokens)
			res.LatencyMS = time.Since(start).Milliseconds()
			if runErr != nil {
				res.Passed = false
				res.FailureReason = runErr.Error()
			} else {
				ok, reason := gradeLiveAnswer(task, finalReply)
				res.Passed = ok
				if !ok {
					res.FailureReason = reason + " | reply=" + headStr(finalReply, 180)
				}
			}
			fmt.Fprintf(os.Stderr, "  [live %s t%d] %-35s pass=%-5v in=%6d (cw=%5d cr=%5d) out=%4d rec=%d $%.4f %s\n",
				arm.Name, trial, task.ID, res.Passed, res.TotalInputEquivalent,
				res.ProviderCacheWrite, res.ProviderCacheRead, res.ProviderOutputTokens,
				res.RecoveryCalls, res.CostUSD, res.FailureReason)
			results = append(results, res)
		}
	}

	// Query total proxy-attributed cache busts recorded in caveman.db for this arm.
	time.Sleep(300 * time.Millisecond)
	busts := px.countCacheBusts()
	if busts > 0 && len(results) > 0 {
		results[0].CacheBusts = busts
	}
	return results, nil
}

func postAnthropicWithRetry(client *http.Client, proxyAddr, apiKey, sessionID string, payload map[string]any) ([]byte, int, error) {
	delays := []time.Duration{4 * time.Second, 10 * time.Second, 20 * time.Second}
	var body []byte
	var code int
	var err error
	for attempt := 0; attempt <= len(delays); attempt++ {
		body, code, err = postAnthropic(client, proxyAddr, apiKey, sessionID, payload)
		if err == nil && code != http.StatusTooManyRequests && code < 500 {
			return body, code, nil
		}
		if attempt < len(delays) {
			time.Sleep(delays[attempt])
		}
	}
	return body, code, err
}

func headStr(s string, maxChars int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	if len(s) <= maxChars {
		return s
	}
	return s[:maxChars] + "..."
}

// Keep unused context import check clean if needed.
var _ = context.Background
