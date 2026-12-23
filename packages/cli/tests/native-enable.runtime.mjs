import { test } from "node:test";
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { createServer as createHttpServer } from "node:http";
import { chmodSync, existsSync, lstatSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, realpathSync, renameSync, rmSync, statSync, symlinkSync, unlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { createServer } from "node:net";
import { dirname, join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { isolatedCliEnv } from "./_cli.mjs";
import { assertHidesChildWindows, assertHidesChildWindowsPython } from "./harness/hidden-window.mjs";

const cli = join(dirname(fileURLToPath(import.meta.url)), "..", "dist", "index.js");

function fixture({ opencodeVersion = "opencode 1.0.0", opencode2Version = null } = {}) {
  const home = mkdtempSync(join(tmpdir(), "cave-native-enable-"));
  const bin = join(home, "bin");
  mkdirSync(bin, { recursive: true });
  // Probe only the fixture's agents. The real machine can carry opencode2
  // beside opencode; inheriting that PATH silently changes the API selection.
  // Keep the runtime separate: Node-path regressions create their own bin/node.
  const runtimeBin = join(home, "runtime-bin");
  mkdirSync(runtimeBin);
  symlinkSync(process.execPath, join(runtimeBin, "node"));
  for (const agent of ["claude", "codex", "hermes", "gemini", "aider"]) {
    writeFileSync(join(bin, agent), `#!/bin/sh\nif [ "$1" = "--version" ]; then echo '${agent} 1.0.0'; fi\n`, { mode: 0o755 });
  }
  writeFileSync(join(bin, "opencode"), `#!/bin/sh\nif [ "$1" = "--version" ]; then echo '${opencodeVersion}'; fi\n`, { mode: 0o755 });
  // @opencode/cli publishes `opencode` and `opencode2` from one package, so a
  // host can carry two majors at once — and both read the same plugins dir.
  if (opencode2Version) {
    writeFileSync(join(bin, "opencode2"), `#!/bin/sh\nif [ "$1" = "--version" ]; then echo '${opencode2Version}'; fi\n`, { mode: 0o755 });
  }
  const mcp = join(bin, "caveman-mcp");
  writeFileSync(mcp, `#!/bin/sh
if [ "$1" = "version" ] && [ "$2" = "--json" ]; then
  printf '%s\n' '{"version":"1.0.0","capabilities":["mcp_recovery"]}'
fi
`, { mode: 0o755 });
  const proxy = join(bin, "caveman-proxy");
  // The bare-spawn branch (no "version --json" args — how enable/wrap actually
  // launch the proxy) only records anything when CAVEMAN_PROXY_SPAWN_LOG is
  // set, so it stays silent for the other tests in this file that never opt in.
  writeFileSync(proxy, `#!/bin/sh
if [ "$1" = "version" ] && [ "$2" = "--json" ]; then
  printf '%s\n' '{"version":"1.0.0","capabilities":["run_state","native_runtime_v1","native_hook_bridge_v1","typed_ccr"]}'
elif [ "$1" = "status" ]; then
  # A Caveman runtime answers where agents are wired, unless the test stopped it.
  if [ -f "$CAVEMAN_HOME/runtime-stopped" ]; then printf '%s\n' '{"owner":"unknown"}'; else printf '%s\n' '{"owner":"start"}'; fi
elif [ $# -eq 0 ] && [ -f "$CAVEMAN_HOME/runtime-stopped" ]; then
  rm -f "$CAVEMAN_HOME/runtime-stopped"
elif [ -n "$CAVEMAN_PROXY_SPAWN_LOG" ]; then
  printf 'listen=%s recovery=%s owner=%s cwd=%s\n' "$CAVEMAN_LISTEN" "$CAVEMAN_RECOVERY" "$CAVEMAN_PROXY_OWNER" "$(pwd -P)" >> "$CAVEMAN_PROXY_SPAWN_LOG"
fi
`, { mode: 0o755 });
  writeFileSync(join(bin, "caveman"), `#!/usr/bin/env node
const fs = require("node:fs");
const input = fs.readFileSync(0, "utf8");
if (process.env.CAVE_NATIVE_CAPTURE && input) fs.appendFileSync(process.env.CAVE_NATIVE_CAPTURE, Buffer.from(input).toString("base64") + "\\n");
if (process.env.CAVE_NATIVE_CWD_CAPTURE) fs.appendFileSync(process.env.CAVE_NATIVE_CWD_CAPTURE, process.cwd() + "\\n");
const event = process.argv[4];
if (process.argv[2] === "shrink-hook") {
  process.stdout.write(JSON.stringify({ hookSpecificOutput: { updatedInput: { command: "caveman shrink -- git status" } } }));
} else if (event === "SessionStart" || event === "PostCompact") {
  process.stdout.write(JSON.stringify({ hookSpecificOutput: { additionalContext: "Caveman Core fixture" } }));
} else if (event === "UserPromptSubmit") {
  process.stdout.write(JSON.stringify({ hookSpecificOutput: { additionalContext: "prompt hint fixture" } }));
} else if (event === "PreToolUse") {
  process.stdout.write(JSON.stringify({ hookSpecificOutput: { additionalContext: "current observation fixture" } }));
} else if (event === "PostToolUse") {
  process.stdout.write(JSON.stringify({ output_replacement: "[CommandResult] full: ccr://fixture" }));
}
`, { mode: 0o755 });
  const env = {
    ...process.env,
    HOME: home,
    USERPROFILE: home,
    CLAUDE_CONFIG_DIR: "",
    CODEX_HOME: "",
    GEMINI_CLI_HOME: "",
    HERMES_HOME: "",
    XDG_CONFIG_HOME: join(home, ".config"),
    CAVEMAN_HOME: join(home, ".caveman"),
    CAVEMAN_MCP_BIN: mcp,
    CAVEMAN_PROXY_BIN: proxy,
    // These tests are about wiring, not the port check: a pinned address keeps a
    // machine that already runs something on 8787 from moving the runtime.
    CAVEMAN_LISTEN: "127.0.0.1:8787",
    // Full CLI suite runs several process-heavy files concurrently. Keep this
    // fixture's valid shell probes distinct from dedicated 2s hung-probe tests.
    CAVE_BINARY_PROBE_TIMEOUT_MS: "10000",
    CAVEMAN_TELEMETRY: "0",
    CAVE_NATIVE_CAPTURE: join(home, "native-capture.jsonl"),
    NO_COLOR: "1",
    PATH: `${bin}:${runtimeBin}:/usr/bin:/bin`,
  };
  // Codex auth mode comes from auth.json alone; still keep the runner's own
  // OPENAI_API_KEY out so no fixture depends on the shell it runs from.
  delete env.OPENAI_API_KEY;
  return { home, env };
}

function run(argv, env, input = undefined, cwd = undefined) {
  return new Promise((resolve, reject) => {
    const child = spawn(process.execPath, [cli, ...argv], { env, cwd });
    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (chunk) => (stdout += chunk));
    child.stderr.on("data", (chunk) => (stderr += chunk));
    child.on("exit", (code) => resolve({ code, stdout, stderr }));
    child.on("error", reject);
    if (input !== undefined) child.stdin.end(input);
  });
}

test("enable/disable claude is idempotent and preserves unrelated later edits", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".claude"), { recursive: true });
  writeFileSync(join(fx.home, ".claude", "settings.json"), JSON.stringify({
    env: { KEEP: "yes" },
    hooks: { SessionStart: [{ hooks: [{ type: "command", command: "keep-start" }] }] },
  }, null, 2) + "\n");
  writeFileSync(join(fx.home, ".claude.json"), JSON.stringify({
    mcpServers: { other: { command: "other-mcp" } },
  }, null, 2) + "\n");

  const first = await run(["enable", "claude"], fx.env);
  assert.equal(first.code, 0, first.stderr);
  assert.match(first.stderr, /host trust remains authoritative/);
  assert.match(first.stderr, /run claude normally/);
  const settingsPath = join(fx.home, ".claude", "settings.json");
  const mcpPath = join(fx.home, ".claude.json");
  const installedBytes = readFileSync(settingsPath, "utf8");
  const settings = JSON.parse(installedBytes);
  assert.equal(settings.env.KEEP, "yes");
  assert.equal(settings.env.ANTHROPIC_BASE_URL, "http://127.0.0.1:8787/w/claude");
  // Default local anthropic upstream is api.anthropic.com, so the install must
  // assert first-party or Claude Code shrinks the context/auto-compact window
  // to 200k behind the proxy route (#865).
  assert.equal(settings.env._CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL, "1");
  // Redirecting the base URL makes Claude Code drop tool search and inline every
  // MCP tool schema, so enable must restore it alongside the route.
  assert.equal(settings.env.ENABLE_TOOL_SEARCH, "true");
  assert.match(installedBytes, /native-hook-fast\.js/);
  assert.match(installedBytes, /native-hook claude/);
  assert.match(installedBytes, /caveman-proxy/);
  assert.match(installedBytes, /shrink-hook/);
  assert.match(JSON.stringify(settings.hooks.PreToolUse), /native-hook claude/);
  assert.match(JSON.stringify(settings.hooks.PostToolUseFailure), /native-hook claude/);
  assert.equal(settings.hooks.PostCompact, undefined, "Claude compact context is delivered by SessionStart source=compact");
  assert.equal(JSON.parse(readFileSync(mcpPath, "utf8")).mcpServers.other.command, "other-mcp");
  assert.match(readFileSync(mcpPath, "utf8"), /caveman-mcp/);
  assert.ok(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")));

  const second = await run(["enable", "claude"], fx.env);
  assert.equal(second.code, 0, second.stderr);
  assert.equal(readFileSync(settingsPath, "utf8"), installedBytes, "second enable must not replace original backup");

  const editedSettings = JSON.parse(readFileSync(settingsPath, "utf8"));
  editedSettings.theme = "dark";
  editedSettings.hooks.SessionStart.push({ hooks: [{ type: "command", command: "later-user-hook" }] });
  writeFileSync(settingsPath, JSON.stringify(editedSettings, null, 2) + "\n");
  const editedMcp = JSON.parse(readFileSync(mcpPath, "utf8"));
  editedMcp.mcpServers.later = { command: "later-mcp" };
  writeFileSync(mcpPath, JSON.stringify(editedMcp, null, 2) + "\n");

  const disabled = await run(["disable", "claude"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const after = JSON.parse(readFileSync(settingsPath, "utf8"));
  assert.equal(after.env.KEEP, "yes");
  assert.equal(after.env.ANTHROPIC_BASE_URL, undefined);
  assert.equal(after.env._CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL, undefined);
  assert.equal(after.env.ENABLE_TOOL_SEARCH, undefined, "disable must withdraw the tool-search default it introduced");
  assert.equal(after.theme, "dark");
  assert.match(JSON.stringify(after), /later-user-hook/);
  assert.doesNotMatch(JSON.stringify(after), /native-hook|shrink-hook/);
  const afterMcp = JSON.parse(readFileSync(mcpPath, "utf8"));
  assert.equal(afterMcp.mcpServers.other.command, "other-mcp");
  assert.equal(afterMcp.mcpServers.later.command, "later-mcp");
  assert.equal(afterMcp.mcpServers.caveman, undefined);
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")), false);
});

test("disable claude withdraws the legacy \"auto\" tool-search default", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".claude"), { recursive: true });
  writeFileSync(join(fx.home, ".claude", "settings.json"), JSON.stringify({ env: { KEEP: "yes" } }, null, 2) + "\n");
  const enabled = await run(["enable", "claude"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);

  // Installs made by earlier releases carry "auto"; disable must still remove it.
  const settingsPath = join(fx.home, ".claude", "settings.json");
  const settings = JSON.parse(readFileSync(settingsPath, "utf8"));
  settings.env.ENABLE_TOOL_SEARCH = "auto";
  writeFileSync(settingsPath, JSON.stringify(settings, null, 2) + "\n");

  const disabled = await run(["disable", "claude"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const after = JSON.parse(readFileSync(settingsPath, "utf8"));
  assert.equal(after.env.KEEP, "yes");
  assert.equal(after.env.ENABLE_TOOL_SEARCH, undefined);
});

test("enable claude preserves a user-set first-party assertion across enable and disable", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".claude"), { recursive: true });
  const settingsPath = join(fx.home, ".claude", "settings.json");
  writeFileSync(settingsPath, JSON.stringify({
    env: { _CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL: "0" },
  }, null, 2) + "\n");

  const enabled = await run(["enable", "claude"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const settings = JSON.parse(readFileSync(settingsPath, "utf8"));
  assert.equal(settings.env._CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL, "0", "user value must survive enable");

  const disabled = await run(["disable", "claude"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const after = JSON.parse(readFileSync(settingsPath, "utf8"));
  assert.equal(after.env._CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL, "0", "user value must survive disable");
});

test("disable claude refuses owned-value conflict and keeps journal", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const path = join(fx.home, ".claude", "settings.json");
  const settings = JSON.parse(readFileSync(path, "utf8"));
  settings.env.ANTHROPIC_BASE_URL = "http://user-changed.example";
  writeFileSync(path, JSON.stringify(settings, null, 2) + "\n");
  const before = readFileSync(path, "utf8");

  const out = await run(["disable", "claude"], fx.env);
  assert.notEqual(out.code, 0);
  assert.match(out.stderr, /changed after enable|refusing destructive disable/i);
  assert.equal(readFileSync(path, "utf8"), before);
  assert.ok(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")));
});

test("clean enable/disable restores exact original bytes", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".claude"), { recursive: true });
  const settingsPath = join(fx.home, ".claude", "settings.json");
  const mcpPath = join(fx.home, ".claude.json");
  const settingsBefore = '{\n  "env": { "EXISTING": "1" },\n  "theme": "light"\n}\n';
  const mcpBefore = '{"mcpServers":{"keep":{"command":"keep"}}}\n';
  writeFileSync(settingsPath, settingsBefore);
  writeFileSync(mcpPath, mcpBefore);
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const disabled = await run(["disable", "claude"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  assert.equal(readFileSync(settingsPath, "utf8"), settingsBefore);
  assert.equal(readFileSync(mcpPath, "utf8"), mcpBefore);
});

test("enable/disable codex owns marked config blocks and preserves unrelated drift", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const configPath = join(fx.home, ".codex", "config.toml");
  const hooksPath = join(fx.home, ".codex", "hooks.json");
  writeFileSync(configPath, 'approval_policy = "never"\n\n[profiles.work]\nmodel = "gpt-5"\n');
  writeFileSync(hooksPath, JSON.stringify({ hooks: { SessionStart: [{ hooks: [{ type: "command", command: "keep-codex" }] }] } }, null, 2) + "\n");

  const enabled = await run(["enable", "codex"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const installed = readFileSync(configPath, "utf8");
  assert.match(installed, /^# >>> caveman:native-root\nmodel_provider = "caveman"/);
  assert.match(installed, /\[model_providers\.caveman\]/);
  assert.match(installed, /base_url = "http:\/\/127\.0\.0\.1:8787\/w\/codex\/v1"/);
  assert.match(installed, /\[mcp_servers\.caveman\]/);
  assert.match(readFileSync(hooksPath, "utf8"), /native-hook codex/);
  assert.match(readFileSync(hooksPath, "utf8"), /keep-codex/);
  const installedHooks = JSON.parse(readFileSync(hooksPath, "utf8")).hooks;
  assert.match(JSON.stringify(installedHooks.PreToolUse), /native-hook codex/);
  assert.match(JSON.stringify(installedHooks.PermissionRequest), /native-hook codex/);
  // Codex has no PostToolUseFailure event (hooks/list drops it), and shrink-hook
  // declines every Codex tool call (#1037): neither is written.
  assert.equal(installedHooks.PostToolUseFailure, undefined);
  assert.doesNotMatch(JSON.stringify(installedHooks), /shrink-hook/);

  writeFileSync(configPath, `${installed}\n# later user comment\n`);
  const hooks = JSON.parse(readFileSync(hooksPath, "utf8"));
  hooks.extra = "keep";
  writeFileSync(hooksPath, JSON.stringify(hooks, null, 2) + "\n");
  const disabled = await run(["disable", "codex"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const afterConfig = readFileSync(configPath, "utf8");
  assert.doesNotMatch(afterConfig, /caveman:native|model_providers\.caveman|mcp_servers\.caveman/);
  assert.match(afterConfig, /approval_policy = "never"/);
  assert.match(afterConfig, /# later user comment/);
  const afterHooks = JSON.parse(readFileSync(hooksPath, "utf8"));
  assert.equal(afterHooks.extra, "keep");
  assert.match(JSON.stringify(afterHooks), /keep-codex/);
  assert.doesNotMatch(JSON.stringify(afterHooks), /native-hook|shrink-hook/);
});

// The tables block ends with [mcp_servers.caveman] followed by the end marker.
// The legacy table stripper used to run before marker removal and swallowed
// that end marker, so the block enable had itself written was rejected as
// "corrupted" on the very next enable/wrap, and doctor reported drift forever.
test("enable codex twice re-parses its own block instead of calling it corrupted", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const configPath = join(fx.home, ".codex", "config.toml");
  writeFileSync(configPath, 'approval_policy = "never"\n');
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  const first = readFileSync(configPath, "utf8");
  const again = await run(["enable", "codex"], fx.env);
  assert.equal(again.code, 0, again.stderr);
  assert.doesNotMatch(again.stderr, /corrupted/);
  const second = readFileSync(configPath, "utf8");
  assert.equal(second.split("# >>> caveman:native-tables").length, 2, "exactly one tables begin marker");
  assert.equal(second.split("# <<< caveman:native-tables").length, 2, "exactly one tables end marker");
  assert.equal(second, first, "a second enable is byte-idempotent");
});

// Codex rewrites config.toml itself (toml_edit): `codex mcp add` regroups the
// mcp_servers tables around Caveman's, `codex features enable` appends a table
// between Caveman's markers, and a Windows path comes back 'literal'-quoted.
// None of that changes what Caveman wrote, so doctor must stay installed and
// disable must take out Caveman's items alone instead of refusing.
test("codex rewriting config.toml around Caveman's tables keeps doctor and disable working", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const configPath = join(fx.home, ".codex", "config.toml");
  writeFileSync(configPath, 'approval_policy = "never"\n');
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  writeFileSync(configPath, readFileSync(configPath, "utf8")
    .replace(/^command = "([^"]+)"$/m, "command = '$1'")
    .replace("[mcp_servers.caveman]", '[mcp_servers.github]\ncommand = "npx"\n\n[mcp_servers.caveman]')
    .replace("# <<< caveman:native-tables", '\n[features]\nartifact = true\n\n[[skills.config]]\npath = "/x/SKILL.md"\nenabled = false\n# <<< caveman:native-tables'));
  assert.equal(JSON.parse((await run(["doctor", "codex"], fx.env)).stdout).state, "installed");
  const disabled = await run(["disable", "codex"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const after = readFileSync(configPath, "utf8");
  assert.doesNotMatch(after, /caveman/);
  assert.match(after, /^approval_policy = "never"$/m);
  assert.match(after, /^\[mcp_servers\.github\]\ncommand = "npx"$/m);
  assert.match(after, /^\[features\]\nartifact = true$/m);
  assert.match(after, /^\[\[skills\.config\]\]\npath = "\/x\/SKILL\.md"\nenabled = false$/m);
});

// A value the user changed in Caveman's own table is theirs: repair refuses to
// overwrite it, so doctor names the way out instead of a --fix that refuses.
test("doctor names the way out of an edited Caveman Codex table, not a --fix that refuses", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const configPath = join(fx.home, ".codex", "config.toml");
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  writeFileSync(configPath, readFileSync(configPath, "utf8").replace('name = "Caveman"', 'name = "My Caveman"'));
  const way = `undo your edit to Codex [model_providers.caveman] in ${configPath} or delete that table, then caveman doctor codex --fix`;
  const bare = await run(["doctor"], fx.env);
  assert.ok(bare.stdout.includes(`✗ codex: wiring degraded · fix: ${way}\n`), bare.stdout);
  assert.equal(JSON.parse((await run(["doctor", "codex"], fx.env)).stdout).repair, way);
  // Taking that way out: --fix writes the table again.
  writeFileSync(configPath, readFileSync(configPath, "utf8").replace(/^\[model_providers\.caveman\]\n(?:.+\n)+\n/m, ""));
  const fixed = await run(["doctor", "codex", "--fix"], fx.env);
  assert.equal(fixed.code, 0, fixed.stderr);
  assert.equal(JSON.parse(fixed.stdout).state, "installed");
});

// Enable takes the root model_provider line out to route through Caveman.
// Disable has to put it back even after Codex saved something else in the file
// (a /model choice, a trusted folder). Enable now leaves a provider of the
// user's own (Azure, Ollama) alone, but installs from earlier CLIs replaced it,
// and disable restores through the same backup either way.
test("disable codex restores the user's own model_provider after Codex edited config.toml", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const configPath = join(fx.home, ".codex", "config.toml");
  writeFileSync(configPath, 'model = "gpt-5.5"\nmodel_provider = "openai"  # pinned on purpose\n');
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  assert.doesNotMatch(readFileSync(configPath, "utf8"), /"openai"/);
  writeFileSync(configPath, readFileSync(configPath, "utf8").replace('model = "gpt-5.5"', 'model = "gpt-5.6"'));
  const disabled = await run(["disable", "codex"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const after = readFileSync(configPath, "utf8");
  assert.match(after, /^model_provider = "openai"  # pinned on purpose$/m);
  assert.match(after, /^model = "gpt-5\.6"$/m);
  assert.doesNotMatch(after, /caveman/);
});

// PowerShell 5.1 and older Notepad save UTF-8 with a BOM. Codex accepts one at
// the start of config.toml, but not in the middle, where prepending Caveman's
// root block used to leave it: Codex then refused to start at all.
test("enable and disable codex keep a UTF-8 BOM at the start of config.toml", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const configPath = join(fx.home, ".codex", "config.toml");
  writeFileSync(configPath, '\uFEFFmodel = "gpt-5.5"\r\n\r\n[mcp_servers.github]\r\ncommand = "npx"\r\n');
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  const installed = readFileSync(configPath, "utf8");
  assert.ok(installed.startsWith("\uFEFF# >>> caveman:native-root\n"), JSON.stringify(installed.slice(0, 40)));
  assert.equal(installed.indexOf("\uFEFF", 1), -1, "no BOM after offset 0");
  writeFileSync(configPath, `${installed}# later\n`);
  assert.equal((await run(["disable", "codex"], fx.env)).code, 0);
  const after = readFileSync(configPath, "utf8");
  assert.ok(after.startsWith('\uFEFFmodel = "gpt-5.5"'), JSON.stringify(after.slice(0, 40)));
  assert.equal(after.indexOf("\uFEFF", 1), -1, "no BOM after offset 0");
});

// Codex never reads OPENAI_API_KEY while auth.json holds a ChatGPT login: its
// stored auth_mode (or a key saved in auth.json) decides. A key exported in the
// shell must not wire the api-key route, nor flip doctor from shell to shell.
test("a codex ChatGPT login stays on the subscription route with OPENAI_API_KEY exported", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const configPath = join(fx.home, ".codex", "config.toml");
  writeFileSync(join(fx.home, ".codex", "auth.json"), JSON.stringify({ auth_mode: "chatgpt", OPENAI_API_KEY: null, tokens: { id_token: "z", access_token: "x", refresh_token: "y", account_id: "acc" } }));
  const keyed = { ...fx.env, OPENAI_API_KEY: "sk-env" };
  assert.equal((await run(["enable", "codex"], keyed)).code, 0);
  assert.match(readFileSync(configPath, "utf8"), /base_url = "http:\/\/127\.0\.0\.1:8787\/chatgpt"/);
  for (const env of [keyed, fx.env]) {
    assert.equal(JSON.parse((await run(["doctor", "codex"], env)).stdout).components.routing, true);
  }
});

// An upgrade or a moved install changes the binary path inside the hook
// command. That is the same hook, so enable must replace the stale entry, not
// append a second (then third) caveman hook per event.
test("enable codex after a binary path change keeps one caveman hook per event", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  writeFileSync(join(fx.home, ".codex", "config.toml"), 'approval_policy = "never"\n');
  writeFileSync(join(fx.home, ".codex", "hooks.json"), JSON.stringify({ hooks: {} }, null, 2) + "\n");
  const first = await run(["enable", "codex"], fx.env);
  assert.equal(first.code, 0, first.stderr);
  const movedProxy = join(fx.home, "moved-caveman-proxy");
  writeFileSync(movedProxy, readFileSync(fx.env.CAVEMAN_PROXY_BIN), { mode: 0o755 });
  // The journal from the earlier install is gone (a different CAVEMAN_HOME, a
  // reinstall), so enable cannot refuse as "degraded" and must merge into the
  // host file it finds. This is the flow that stacked three hook sets.
  rmSync(join(fx.home, ".caveman", "integrations", "codex.json"), { force: true });
  const again = await run(["enable", "codex"], { ...fx.env, CAVEMAN_PROXY_BIN: movedProxy });
  assert.equal(again.code, 0, again.stderr);
  const hooks = JSON.parse(readFileSync(join(fx.home, ".codex", "hooks.json"), "utf8")).hooks;
  for (const [event, list] of Object.entries(hooks)) {
    const native = list.filter((entry) => JSON.stringify(entry).includes("native-hook codex"));
    assert.equal(native.length, 1, `${event} has ${native.length} caveman native hooks`);
    assert.match(JSON.stringify(native[0]), /moved-caveman-proxy/, `${event} must point at the current binary`);
  }
});

// enable writes config.toml to route every Codex request through the local
// proxy but, until this test, nothing asserted the proxy is actually spawned
// — config.toml pointed at a proxy that might never be running (#1051). Also
// guards the two follow-up review findings on that fix: CAVEMAN_RECOVERY must
// be recomputed, never let a stray inherited value survive into the spawned
// proxy's env, and CAVEMAN_PROXY_OWNER must be "wrap" (the hook-revived
// proxy's 30-minute-idle-exit lifecycle), not the immortal one "start" gets.
async function unusedGateway() {
  const server = createServer();
  await new Promise((resolve, reject) => { server.once("error", reject); server.listen(0, "127.0.0.1", resolve); });
  const url = `http://127.0.0.1:${server.address().port}`;
  await new Promise((resolve) => server.close(resolve));
  return url;
}

test("enable codex spawns the local proxy with explicit recovery/owner, not inherited env", async () => {
  const fx = fixture();
  const spawnLog = join(fx.home, "proxy-spawn.log");
  // A stray CAVEMAN_RECOVERY in the parent env (left over from an earlier
  // wrap/start in the same shell) must not leak into the proxy this spawns —
  // the fixture's caveman-mcp stub reports mcp_recovery, so the correctly
  // recomputed value is "mcp"; this planted value is neither that nor empty,
  // so it only proves anything if it does NOT show up in the log.
  const gateway = await unusedGateway();
  const env = { ...fx.env, CAVE_GATEWAY_URL: gateway, CAVEMAN_PROXY_SPAWN_LOG: spawnLog, CAVEMAN_RECOVERY: "stale-leaked-value" };
  mkdirSync(join(fx.home, ".codex"), { recursive: true });

  const out = await run(["enable", "codex"], env);
  assert.equal(out.code, 0, out.stderr);

  // The spawn is fire-and-forget from enable's own perspective; give the
  // detached stub a moment to write its log line.
  for (let i = 0; i < 20 && !existsSync(spawnLog); i++) {
    await new Promise((resolve) => setTimeout(resolve, 50));
  }
  assert.ok(existsSync(spawnLog), "enable never spawned the local proxy");
  const logged = readFileSync(spawnLog, "utf8").trim();
  assert.ok(logged.includes(`listen=${new URL(gateway).host} `), "spawned proxy must listen where config.toml just routed Codex to");
  assert.match(logged, /recovery=mcp\b/, "CAVEMAN_RECOVERY must be recomputed from the current MCP install, not inherited");
  assert.doesNotMatch(logged, /stale-leaked-value/, "a stray parent-env CAVEMAN_RECOVERY must never survive into the spawn");
  assert.match(logged, /owner=wrap\b/, "enable's proxy must share the hook-revived (wrap) lifecycle, not the immortal one \"start\" gets");
});

// Re-running `enable` is exactly what someone does when the route is dead, so
// the installed-state branch has to reach the proxy startup too. It returns
// "already" before the mutation work, so gating startup on a fresh install made
// it an accidental side effect of the first install rather than something the
// command does.
test("a second enable still starts the proxy when nothing is listening", async () => {
  const fx = fixture();
  fx.env.CAVE_GATEWAY_URL = await unusedGateway();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });

  const first = await run(["enable", "codex"], fx.env);
  assert.equal(first.code, 0, first.stderr);

  // Only now start recording, so the log can only contain the second run's spawn.
  const spawnLog = join(fx.home, "proxy-spawn-second.log");
  const second = await run(["enable", "codex"], { ...fx.env, CAVEMAN_PROXY_SPAWN_LOG: spawnLog });
  assert.equal(second.code, 0, second.stderr);
  assert.match(second.stderr, /already enabled/, "precondition: the second run must take the installed-state branch");

  for (let i = 0; i < 20 && !existsSync(spawnLog); i++) {
    await new Promise((resolve) => setTimeout(resolve, 50));
  }
  assert.ok(existsSync(spawnLog), "a repeated enable must still revive a dead proxy");
  assert.ok(readFileSync(spawnLog, "utf8").includes(`listen=${new URL(fx.env.CAVE_GATEWAY_URL).host} `));
});

// The runtime outlives the command that starts it. Started in a project, it
// would hold that directory: the volume cannot be ejected, and on Windows the
// folder cannot be deleted or renamed, until `caveman stop`.
test("the background runtime never keeps the project it was started from as its working directory", async () => {
  const fx = fixture();
  const project = mkdtempSync(join(tmpdir(), "cave-project-"));
  const spawnLog = join(fx.home, "proxy-spawn-cwd.log");
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  try {
    const out = await run(["enable", "codex"], { ...fx.env, CAVE_GATEWAY_URL: await unusedGateway(), CAVEMAN_PROXY_SPAWN_LOG: spawnLog }, undefined, project);
    assert.equal(out.code, 0, out.stderr);
    for (let i = 0; i < 20 && !existsSync(spawnLog); i++) {
      await new Promise((resolve) => setTimeout(resolve, 50));
    }
    assert.ok(existsSync(spawnLog), "enable never spawned the local proxy");
    const logged = readFileSync(spawnLog, "utf8");
    assert.ok(logged.includes(` cwd=${realpathSync(fx.home)}\n`), logged);
  } finally {
    rmSync(project, { recursive: true, force: true });
  }
});

// Every other spawn site (agentShortcut, the native hook) gates on !opts.noProxy.
test("enable does not start the proxy when the user's config disables it", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  mkdirSync(fx.env.CAVEMAN_HOME, { recursive: true });
  writeFileSync(
    join(fx.env.CAVEMAN_HOME, "cloud.json"),
    JSON.stringify({ wrap: { proxy: false } }, null, 2),
  );

  const spawnLog = join(fx.home, "proxy-spawn-disabled.log");
  const out = await run(["enable", "codex"], { ...fx.env, CAVEMAN_PROXY_SPAWN_LOG: spawnLog });
  assert.equal(out.code, 0, out.stderr);

  // Give a spawn that should never happen the same grace the positive test gives one.
  await new Promise((resolve) => setTimeout(resolve, 600));
  assert.equal(existsSync(spawnLog), false, "enable must not start a proxy the config switched off");
});

test("enable fails before host writes when current MCP binary is missing", async () => {
  const fx = fixture();
  const env = { ...fx.env, CAVEMAN_MCP_BIN: join(fx.home, "missing-mcp"), PATH: "/usr/bin:/bin" };
  const out = await run(["enable", "claude"], env);
  assert.notEqual(out.code, 0);
  assert.equal(existsSync(join(fx.home, ".claude", "settings.json")), false);
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")), false);
});

test("enable fails before host writes when current local proxy binary is missing", async () => {
  const fx = fixture();
  const env = { ...fx.env, CAVEMAN_PROXY_BIN: join(fx.home, "missing-proxy") };
  const out = await run(["enable", "claude"], env);
  assert.notEqual(out.code, 0);
  assert.match(out.stderr, /caveman-proxy not found/);
  assert.equal(existsSync(join(fx.home, ".claude", "settings.json")), false);
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")), false);
});

test("native hook bridge capability is probed independently from runtime capability", async () => {
  const fx = fixture();
  writeFileSync(fx.env.CAVEMAN_PROXY_BIN, `#!/bin/sh
if [ "$1" = "version" ] && [ "$2" = "--json" ]; then
  printf '%s\n' '{"version":"older","capabilities":["run_state","native_runtime_v1","typed_ccr"]}'
fi
`, { mode: 0o755 });
  const out = await run(["enable", "claude"], fx.env);
  assert.equal(out.code, 0, out.stderr);
  const settings = readFileSync(join(fx.home, ".claude", "settings.json"), "utf8");
  assert.match(settings, /native-hook-fast\.js.*native-hook claude/);
  assert.doesNotMatch(settings, /caveman-proxy[^\n]*native-hook claude/);
});

test("enable refuses invalid Claude-owned container shapes without writes", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".claude"), { recursive: true });
  const path = join(fx.home, ".claude", "settings.json");
  const before = '{"env":"keep-this-invalid-value"}\n';
  writeFileSync(path, before);
  const out = await run(["enable", "claude"], fx.env);
  assert.notEqual(out.code, 0);
  assert.match(out.stderr, /env must be a JSON object/);
  assert.equal(readFileSync(path, "utf8"), before);
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")), false);
});

test("disable refuses a removed pre-existing file and keeps journal", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".claude"), { recursive: true });
  const path = join(fx.home, ".claude", "settings.json");
  writeFileSync(path, '{"theme":"before"}\n');
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const { unlinkSync } = await import("node:fs");
  unlinkSync(path);
  const out = await run(["disable", "claude"], fx.env);
  assert.notEqual(out.code, 0);
  assert.match(out.stderr, /was removed after enable/);
  assert.ok(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")));
});

// The installer's always-on Codex hook (`--only codex`) injects the caveman voice
// every session. Once Caveman wires Codex natively, output is the one injection:
// enable leaves the installer's entry out, and disable does not bring it back,
// so `caveman disable codex` / `off --all` leave Codex with none.
test("enable codex takes over from the installer's always-on hook, and disable leaves neither", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const hooksPath = join(fx.home, ".codex", "hooks.json");
  const foreign = { hooks: [{ type: "command", command: "echo foreign" }] };
  const installer = { matcher: "startup|resume|clear|compact", hooks: [{ type: "command", command: `node "${join(fx.home, ".codex", "caveman", "hooks", "codex-sessionstart.js")}"`, timeout: 5 }] };
  writeFileSync(hooksPath, JSON.stringify({ hooks: { SessionStart: [foreign, installer] } }, null, 2) + "\n");

  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  const wired = JSON.parse(readFileSync(hooksPath, "utf8")).hooks.SessionStart;
  assert.doesNotMatch(JSON.stringify(wired), /codex-sessionstart/);
  assert.deepEqual(wired[0], foreign);
  assert.match(JSON.stringify(wired), /native-hook codex/);
  assert.equal(JSON.parse((await run(["doctor", "codex"], fx.env)).stdout).state, "installed");

  const disabled = await run(["disable", "codex"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  assert.deepEqual(JSON.parse(readFileSync(hooksPath, "utf8")), { hooks: { SessionStart: [foreign] } });
});

// Windows PowerShell 5.1 saves hooks.json with a BOM; disable keeps it when it
// leaves the installer's hook out.
test("disable codex keeps a hooks.json BOM when it leaves the installer's hook out", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const hooksPath = join(fx.home, ".codex", "hooks.json");
  const foreign = { hooks: [{ type: "command", command: "echo foreign" }] };
  const installer = { hooks: [{ type: "command", command: `node "${join(fx.home, ".codex", "caveman", "hooks", "codex-sessionstart.js")}"` }] };
  writeFileSync(hooksPath, `\uFEFF${JSON.stringify({ hooks: { SessionStart: [foreign, installer] } }, null, 2)}\n`);
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  const disabled = await run(["disable", "codex"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const after = readFileSync(hooksPath, "utf8");
  assert.ok(after.startsWith("\uFEFF"), JSON.stringify(after.slice(0, 8)));
  assert.deepEqual(JSON.parse(after.slice(1)), { hooks: { SessionStart: [foreign] } });
});

test("doctor accepts reordered managed Codex hook keys", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  const path = join(fx.home, ".codex", "hooks.json");
  const hooks = JSON.parse(readFileSync(path, "utf8"));
  for (const entries of Object.values(hooks.hooks)) {
    for (const entry of entries) {
      entry.hooks = entry.hooks.map(({ type, command, ...rest }) => ({ command, ...rest, type }));
    }
  }
  writeFileSync(path, JSON.stringify(hooks, null, 2) + "\n");

  const checked = await run(["doctor", "codex"], fx.env);
  assert.equal(checked.code, 0, checked.stdout + checked.stderr);
  assert.equal(JSON.parse(checked.stdout).state, "installed");
});

for (const [field, change] of [
  ["timeout", (entry) => { entry.hooks[0].timeout = 30; }],
  ["matcher", (entry) => { entry.matcher = "Bash"; }],
  ["permissionDecision", (entry) => { entry.hooks[0].permissionDecision = "allow"; }],
]) {
  test(`managed Codex hook comparison preserves ${field} drift`, async () => {
    const fx = fixture();
    assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
    const path = join(fx.home, ".codex", "hooks.json");
    const hooks = JSON.parse(readFileSync(path, "utf8"));
    const native = hooks.hooks.PreToolUse[0];
    change(native);
    writeFileSync(path, JSON.stringify(hooks, null, 2) + "\n");
    const checked = await run(["doctor", "codex"], fx.env);
    assert.notEqual(checked.code, 0);
    assert.equal(JSON.parse(checked.stdout).state, "degraded");

    // Legacy shrink entries must still fail destructive-removal preflight.
    const shrink = { hooks: [{ command: `${join(fx.home, "bin", "caveman")} shrink-hook`, type: "command" }] };
    change(shrink);
    hooks.hooks.PreToolUse.push(shrink);
    const before = JSON.stringify(hooks, null, 2) + "\n";
    writeFileSync(path, before);
    const disabled = await run(["disable", "codex"], fx.env);
    assert.notEqual(disabled.code, 0);
    assert.match(disabled.stderr, /Caveman hook changed after enable; refusing destructive disable/);
    assert.equal(readFileSync(path, "utf8"), before);
  });
}

// An install from before carries a shrink-hook entry (a second PreToolUse hook
// on every Codex tool call that declines it) and a PostToolUseFailure entry
// Codex never runs. Doctor sends it to --fix, which takes both out.
test("doctor --fix takes the shrink-hook and PostToolUseFailure entries out of an older Codex install", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const hooksPath = join(fx.home, ".codex", "hooks.json");
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  const hooks = JSON.parse(readFileSync(hooksPath, "utf8"));
  const native = hooks.hooks.SessionStart.find((entry) => /native-hook codex/.test(entry.hooks[0].command));
  hooks.hooks.PreToolUse.push({ hooks: [{ command: `${join(fx.home, "bin", "caveman")} shrink-hook`, type: "command" }] });
  native.hooks = native.hooks.map(({ type, command, ...rest }) => ({ command, ...rest, type }));
  const foreign = { matcher: "Bash", hooks: [{ command: "echo foreign", type: "command", timeout: 15 }] };
  hooks.hooks.PreToolUse.push(foreign);
  hooks.hooks.PostToolUseFailure = [native];
  writeFileSync(hooksPath, JSON.stringify(hooks, null, 2) + "\n");

  assert.equal(JSON.parse((await run(["doctor", "codex"], fx.env)).stdout).state, "degraded");
  const fixed = await run(["doctor", "codex", "--fix"], fx.env);
  assert.equal(fixed.code, 0, fixed.stdout + fixed.stderr);
  const after = JSON.parse(readFileSync(hooksPath, "utf8")).hooks;
  assert.equal(after.PostToolUseFailure, undefined);
  assert.doesNotMatch(JSON.stringify(after), /shrink-hook/);
  assert.equal(after.PreToolUse.length, 2);
  assert.deepEqual(after.PreToolUse[0], foreign);
});

// The hash Codex records when /hooks trusts a hooks.json SessionStart group:
// sha256 of the sorted-key compact JSON of the event, the matcher and the
// handler, its timeout defaulted to 600 s.
function codexHookHash(group) {
  const hook = group.hooks[0];
  const handler = { async: hook.async === true, command: hook.command, ...(hook.statusMessage ? { statusMessage: hook.statusMessage } : {}), timeout: hook.timeout ?? 600, type: "command" };
  const identity = { event_name: "session_start", hooks: [handler], ...(group.matcher ? { matcher: group.matcher } : {}) };
  return `sha256:${createHash("sha256").update(JSON.stringify(identity)).digest("hex")}`;
}

// What Codex's /hooks records once the user trusts Caveman's SessionStart hook.
// The key names CODEX_HOME canonicalized when it is set, ~/.codex as is otherwise.
function trustCodexHooks(home, { canonical = true } = {}) {
  const hooksPath = join(home, ".codex", "hooks.json");
  const configPath = join(home, ".codex", "config.toml");
  const groups = JSON.parse(readFileSync(hooksPath, "utf8")).hooks.SessionStart;
  const group = groups.findIndex((entry) => /native-hook codex/.test(entry.hooks[0].command));
  const key = `${canonical ? realpathSync(hooksPath) : hooksPath}:session_start:${group}:0`;
  writeFileSync(configPath, `${readFileSync(configPath, "utf8")}\n[hooks.state.${JSON.stringify(key)}]\ntrusted_hash = "${codexHookHash(groups[group])}"\n`);
}

// Codex runs a hook from hooks.json only once the user trusts it in /hooks.
// Until then no Caveman hook runs: no Core, and nothing restarts the runtime
// after a reboot. Untrusted is the default (Caveman never trusts for the user),
// so it is not a broken install; doctor says it and how to trust them.
test("doctor codex reports Caveman's hooks untrusted until /hooks trusts them", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  const untrusted = JSON.parse((await run(["doctor", "codex"], fx.env)).stdout);
  assert.equal(untrusted.state, "installed");
  assert.equal(untrusted.components.lifecycle_hooks, false);
  assert.equal(untrusted.core_active, false);
  assert.equal(untrusted.capabilities.session_start.active, false);
  assert.deepEqual(untrusted.warnings, ["Caveman's hooks do not run until Codex trusts them · open /hooks in Codex once and trust them, so the local runtime restarts by itself"]);
  trustCodexHooks(fx.home, { canonical: false });
  const trusted = JSON.parse((await run(["doctor", "codex"], fx.env)).stdout);
  assert.equal(trusted.components.lifecycle_hooks, true);
  assert.equal(trusted.core_active, true);
  assert.equal(trusted.capabilities.session_start.active, true);
  assert.deepEqual(trusted.warnings, []);
});

// Codex keys trust by position and skips a hook whose hash differs from the
// one recorded there. The installer's hook at SessionStart[0], trusted, makes
// way for Caveman's at the same index: that hash is the installer's, so Codex
// runs neither, and doctor must not read it as trusted.
test("doctor codex reads a trust hash recorded for another hook at the same position as untrusted", async () => {
  // The command shape codex 0.161.0 recorded in /hooks, with generic paths;
  // the hash is codexHookHash's for this exact string.
  const recorded = { hooks: [{ type: "command", command: "'/tmp/cvx-codex-test.b7mQlW/gobin/caveman-proxy' native-hook codex --adapter '/Users/dev/src/caveman/packages/cli/dist/native-hook-fast.js' --node '/Users/dev/.local/share/fnm/node-versions/v22.22.2/installation/bin/node'" }] };
  assert.equal(codexHookHash(recorded), "sha256:31e1802ee3591164d6bc9e98f347d97e35c7ca137b74cc4c96d211fe2a67562b");
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const hooksPath = join(fx.home, ".codex", "hooks.json");
  const configPath = join(fx.home, ".codex", "config.toml");
  const installer = { matcher: "startup|resume|clear|compact", hooks: [{ type: "command", command: `node "${join(fx.home, ".codex", "caveman", "hooks", "codex-sessionstart.js")}"`, timeout: 5 }] };
  writeFileSync(hooksPath, JSON.stringify({ hooks: { SessionStart: [installer] } }, null, 2) + "\n");
  writeFileSync(configPath, `[hooks.state.${JSON.stringify(`${hooksPath}:session_start:0:0`)}]\ntrusted_hash = "${codexHookHash(installer)}"\n`);
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  const groups = JSON.parse(readFileSync(hooksPath, "utf8")).hooks.SessionStart;
  assert.equal(groups.length, 1);
  const stale = JSON.parse((await run(["doctor", "codex"], fx.env)).stdout);
  assert.equal(stale.components.lifecycle_hooks, false);
  assert.deepEqual(stale.warnings, ["Caveman's hooks do not run until Codex trusts them · open /hooks in Codex once and trust them, so the local runtime restarts by itself"]);
  // /hooks records this hook's hash at the same key.
  writeFileSync(configPath, readFileSync(configPath, "utf8").replace(codexHookHash(installer), codexHookHash(groups[0])));
  const trusted = JSON.parse((await run(["doctor", "codex"], fx.env)).stdout);
  assert.equal(trusted.components.lifecycle_hooks, true);
  assert.deepEqual(trusted.warnings, []);
});

// A `]` in CODEX_HOME sits inside the quoted hooks.state key; a hook the user
// turned off in /hooks (enabled = false) does not run though it is trusted.
test("doctor codex reads trust under a CODEX_HOME with a ], and not for a hook turned off", async () => {
  const fx = fixture();
  const codexHome = join(fx.home, "co]dex");
  mkdirSync(codexHome, { recursive: true });
  const env = { ...fx.env, CODEX_HOME: codexHome };
  assert.equal((await run(["enable", "codex"], env)).code, 0);
  const hooksPath = join(codexHome, "hooks.json");
  const configPath = join(codexHome, "config.toml");
  const groups = JSON.parse(readFileSync(hooksPath, "utf8")).hooks.SessionStart;
  const group = groups.findIndex((entry) => /native-hook codex/.test(entry.hooks[0].command));
  const key = `${realpathSync(hooksPath)}:session_start:${group}:0`;
  writeFileSync(configPath, `${readFileSync(configPath, "utf8")}\n[hooks.state.${JSON.stringify(key)}]\ntrusted_hash = "${codexHookHash(groups[group])}"\n`);
  assert.equal(JSON.parse((await run(["doctor", "codex"], env)).stdout).components.lifecycle_hooks, true);
  writeFileSync(configPath, `${readFileSync(configPath, "utf8")}enabled = false\n`);
  assert.equal(JSON.parse((await run(["doctor", "codex"], env)).stdout).components.lifecycle_hooks, false);
});

// Codex declines command-output rewrite since #1037, so doctor never claims one.
test("doctor does not claim a Codex tool rewrite that shrink-hook declines", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  writeFileSync(join(fx.home, ".codex", "config.toml"), 'approval_policy = "never"\n');
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  trustCodexHooks(fx.home);
  const out = await run(["doctor", "codex"], fx.env);
  const result = JSON.parse(out.stdout);
  assert.equal(result.components.tool_rewrite, false, "Codex commands are no longer rewritten");
  // The rest of the integration is untouched: this is a claim fix, not a downgrade.
  assert.equal(result.components.lifecycle_hooks, true);
  assert.equal(result.components.routing, true);
});

// A reboot or `caveman stop` leaves Codex wired to a runtime that is down, and
// `codex exec` retries forever. Doctor says so instead of "installed", and
// --fix starts it the way enable does.
test("doctor codex reads degraded while the runtime is down, and --fix starts it", async () => {
  const fx = fixture();
  // Port 9: nothing listens there, so the runtime is the stub's, never this machine's 8787.
  const spawned = join(fx.home, "proxy-spawns.log");
  const env = { ...fx.env, CAVE_GATEWAY_URL: "http://127.0.0.1:9", CAVEMAN_LISTEN: "127.0.0.1:9", CAVEMAN_PROXY_SPAWN_LOG: spawned };
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  assert.equal((await run(["enable", "codex"], env)).code, 0);
  // Enable starts the runtime detached; it has to have run before it is stopped.
  for (let i = 0; i < 100 && !existsSync(spawned); i++) await new Promise((resolve) => setTimeout(resolve, 50));
  writeFileSync(join(fx.home, ".caveman", "runtime-stopped"), "");
  const down = await run(["doctor", "codex"], env);
  assert.notEqual(down.code, 0);
  const result = JSON.parse(down.stdout);
  assert.equal(result.state, "degraded");
  assert.equal(result.components.routing, false);
  assert.equal(result.components.shared_runtime, false);
  assert.equal(result.warnings[0], "the local runtime is not running · start it: caveman doctor codex --fix");
  const fixed = await run(["doctor", "codex", "--fix"], env);
  assert.equal(fixed.code, 0, fixed.stdout + fixed.stderr);
  assert.equal(JSON.parse(fixed.stdout).fix.result, "started");
  assert.equal(JSON.parse(fixed.stdout).state, "installed");
});

// Everyone who ran `caveman enable codex` on an api key before #1045 has the
// route-less base_url in ~/.codex/config.toml and a 404 on every `codex exec`.
// They must land in the state the CLI already knows how to fix, not in a
// silently-wrong install that reads healthy.
test("a codex install carrying the pre-/v1 route reads degraded and repairs to /v1", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const configPath = join(fx.home, ".codex", "config.toml");
  writeFileSync(join(fx.home, ".codex", "auth.json"), JSON.stringify({ OPENAI_API_KEY: "sk-local" }));
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  assert.match(readFileSync(configPath, "utf8"), /base_url = "http:\/\/127\.0\.0\.1:8787\/w\/codex\/v1"/);

  // Rewind to exactly what the old writer produced, journal included.
  const journalPath = join(fx.home, ".caveman", "integrations", "codex.json");
  const rewind = (text) => text.replaceAll("/w/codex/v1", "/w/codex");
  writeFileSync(configPath, rewind(readFileSync(configPath, "utf8")));
  writeFileSync(journalPath, rewind(readFileSync(journalPath, "utf8")));

  const doctor = await run(["doctor", "codex"], fx.env);
  assert.notEqual(doctor.code, 0);
  const result = JSON.parse(doctor.stdout);
  assert.equal(result.state, "degraded");
  assert.equal(result.components.routing, false);
  assert.equal(result.repair, "caveman doctor codex --fix");

  assert.equal((await run(["doctor", "codex", "--fix"], fx.env)).code, 0);
  assert.match(readFileSync(configPath, "utf8"), /base_url = "http:\/\/127\.0\.0\.1:8787\/w\/codex\/v1"/);
  assert.equal(JSON.parse((await run(["doctor", "codex"], fx.env)).stdout).state, "installed");
});

test("doctor reports Codex routing degraded when auth lane changes", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const authPath = join(fx.home, ".codex", "auth.json");
  writeFileSync(authPath, JSON.stringify({ OPENAI_API_KEY: "sk-local" }));
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  writeFileSync(authPath, JSON.stringify({ tokens: { account_id: "acct_1" } }));
  const out = await run(["doctor", "codex"], fx.env);
  assert.notEqual(out.code, 0);
  const result = JSON.parse(out.stdout);
  assert.equal(result.state, "degraded");
  assert.equal(result.components.routing, false);
  assert.equal(result.launchable, true);
  assert.equal(result.tested, false);
  assert.equal(result.version_status, "newer_unknown");
  assert.equal(result.capabilities.provider_proxy.supported, true);
  assert.equal(result.capabilities.provider_proxy.active, false);
  assert.equal(result.capabilities.post_tool_rewrite.supported, false);
  assert.equal(result.repair, "caveman doctor codex --fix");
});

test("codex SessionStart hook self-heals a stale route after api-key to subscription auth switch", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const authPath = join(fx.home, ".codex", "auth.json");
  const configPath = join(fx.home, ".codex", "config.toml");
  writeFileSync(authPath, JSON.stringify({ OPENAI_API_KEY: "sk-local" }));
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  assert.match(readFileSync(configPath, "utf8"), /base_url = "http:\/\/127\.0\.0\.1:8787\/w\/codex\/v1"/);
  writeFileSync(authPath, JSON.stringify({ tokens: { account_id: "acct_1" } }));
  const hookOut = await run(["native-hook", "codex"], fx.env, JSON.stringify({ hook_event_name: "SessionStart", session_id: "s1" }));
  assert.equal(hookOut.code, 0, hookOut.stderr);
  assert.match(readFileSync(configPath, "utf8"), /base_url = "http:\/\/127\.0\.0\.1:8787\/chatgpt"/);
  const after = JSON.parse((await run(["doctor", "codex"], fx.env)).stdout);
  assert.equal(after.state, "installed");
  assert.equal(after.components.routing, true);
});

test("codex SessionStart hook self-heals a stale route after subscription to api-key auth switch", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const authPath = join(fx.home, ".codex", "auth.json");
  const configPath = join(fx.home, ".codex", "config.toml");
  writeFileSync(authPath, JSON.stringify({ tokens: { account_id: "acct_1" } }));
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  assert.match(readFileSync(configPath, "utf8"), /base_url = "http:\/\/127\.0\.0\.1:8787\/chatgpt"/);
  writeFileSync(authPath, JSON.stringify({ OPENAI_API_KEY: "sk-local" }));
  const hookOut = await run(["native-hook", "codex"], fx.env, JSON.stringify({ hook_event_name: "SessionStart", session_id: "s1" }));
  assert.equal(hookOut.code, 0, hookOut.stderr);
  assert.match(readFileSync(configPath, "utf8"), /base_url = "http:\/\/127\.0\.0\.1:8787\/w\/codex\/v1"/);
  const after = JSON.parse((await run(["doctor", "codex"], fx.env)).stdout);
  assert.equal(after.state, "installed");
  assert.equal(after.components.routing, true);
});

test("codex SessionStart hook leaves config alone when degraded for an unrelated reason", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const authPath = join(fx.home, ".codex", "auth.json");
  const configPath = join(fx.home, ".codex", "config.toml");
  writeFileSync(authPath, JSON.stringify({ OPENAI_API_KEY: "sk-local" }));
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  const configBefore = readFileSync(configPath, "utf8");
  // Force a degraded state that has nothing to do with routing: mark the
  // installed pack as older than what this build ships, same as an in-place
  // CLI upgrade would leave behind. Routing itself is untouched and still
  // matches the current auth mode.
  const journalPath = join(fx.home, ".caveman", "integrations", "codex.json");
  const journal = JSON.parse(readFileSync(journalPath, "utf8"));
  journal.pack_version = "0.0.1";
  writeFileSync(journalPath, JSON.stringify(journal, null, 2));
  const before = JSON.parse((await run(["doctor", "codex"], fx.env)).stdout);
  assert.equal(before.state, "degraded");
  assert.equal(before.components.routing, true, "routing itself must still be healthy in this fixture");
  const hookOut = await run(["native-hook", "codex"], fx.env, JSON.stringify({ hook_event_name: "SessionStart", session_id: "s1" }));
  assert.equal(hookOut.code, 0, hookOut.stderr);
  assert.equal(readFileSync(configPath, "utf8"), configBefore, "config.toml must not be rewritten for non-routing drift");
});

test("codex SessionStart route check never spawns the codex binary when the route is current", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  writeFileSync(join(fx.home, ".codex", "auth.json"), JSON.stringify({ OPENAI_API_KEY: "sk-local" }));
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);
  // The delegated SessionStart gets 3s in total; a `codex --version` probe
  // per launch spends part of that on every session start for nothing.
  const spawnLog = join(fx.home, "codex-spawns.log");
  writeFileSync(join(fx.home, "bin", "codex"), `#!/bin/sh\necho "$@" >> '${spawnLog}'\nif [ "$1" = "--version" ]; then echo 'codex 1.0.0'; fi\n`, { mode: 0o755 });
  const hookOut = await run(["native-hook", "codex"], fx.env, JSON.stringify({ hook_event_name: "SessionStart", session_id: "s1" }));
  assert.equal(hookOut.code, 0, hookOut.stderr);
  assert.equal(existsSync(spawnLog) ? readFileSync(spawnLog, "utf8") : "", "");
});

test("doctor reports a present but unlaunchable host as unavailable", async () => {
  const fx = fixture();
  writeFileSync(join(fx.home, "bin", "codex"), "#!/bin/sh\nexit 127\n", { mode: 0o755 });
  const out = await run(["doctor", "codex"], fx.env);
  assert.notEqual(out.code, 0);
  const result = JSON.parse(out.stdout);
  assert.equal(result.binary_present, true);
  assert.equal(result.launchable, false);
  assert.equal(result.available, false);
  assert.equal(result.state, "unavailable");
  assert.equal(result.version_probe_error, "version_probe_exit_127");
});

test("a native install honors think.shrink=false, and a repair keeps the entry out", async () => {
  const fx = fixture();

  // Accept control first: with the rewrite ON the entry is written, so the
  // assertions below separate "off is honored" from "nothing was written".
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const settingsPath = join(fx.home, ".claude", "settings.json");
  assert.match(readFileSync(settingsPath, "utf8"), /shrink-hook/);

  const configDir = fx.env.CAVEMAN_HOME;
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "cloud.json"), JSON.stringify({ think: { shrink: false } }, null, 2));

  // Turning the switch off makes the existing install genuinely out of sync,
  // and doctor says so instead of calling an unwanted entry healthy.
  const degraded = await run(["doctor", "claude"], fx.env);
  assert.notEqual(degraded.code, 0);
  assert.equal(JSON.parse(degraded.stdout).state, "degraded");

  // ...and the repair the CLI itself recommends now HONORS the choice. Before
  // #1049 this is where the manual removal was undone: --fix rewrote the entry
  // back in, every time, and `caveman disable` was the only way out.
  const repaired = await run(["doctor", "claude", "--fix"], fx.env);
  assert.equal(repaired.code, 0, repaired.stderr);
  const afterFix = readFileSync(settingsPath, "utf8");
  assert.doesNotMatch(afterFix, /shrink-hook/, "doctor --fix must honor think.shrink=false");
  // ...and takes nothing else with it.
  assert.match(afterFix, /native-hook claude/);
  assert.equal(JSON.parse(afterFix).env.ANTHROPIC_BASE_URL, "http://127.0.0.1:8787/w/claude");

  // The install is healthy again, so nothing keeps nagging the user to --fix.
  const healthy = await run(["doctor", "claude"], fx.env);
  assert.equal(JSON.parse(healthy.stdout).state, "installed");

  // A second repair is a no-op rather than a reinstatement.
  assert.equal((await run(["doctor", "claude", "--fix"], fx.env)).code, 0);
  assert.doesNotMatch(readFileSync(settingsPath, "utf8"), /shrink-hook/);

  // And turning it back on is still a one-command round trip.
  writeFileSync(join(configDir, "cloud.json"), JSON.stringify({ think: { shrink: true } }, null, 2));
  assert.equal((await run(["doctor", "claude", "--fix"], fx.env)).code, 0);
  assert.match(readFileSync(settingsPath, "utf8"), /shrink-hook/);
});

test("the env switch honors think.shrink=false the same way", async () => {
  const fx = fixture();
  const off = { ...fx.env, CAVEMAN_SHRINK: "0" };
  assert.equal((await run(["enable", "claude"], off)).code, 0);
  const settings = readFileSync(join(fx.home, ".claude", "settings.json"), "utf8");
  assert.doesNotMatch(settings, /shrink-hook/);
  assert.match(settings, /native-hook claude/);
});

test("a shrink entry an earlier install left behind does not survive think.shrink=false", async () => {
  const fx = fixture();
  // A standalone/plugin install, or any caveman old enough to predate #1049,
  // leaves this entry in the host file. `enable` merges into that file rather
  // than starting from an empty one, so honoring the switch only on the
  // entries we ADD leaves the rewrite live on exactly the machines that asked
  // for it to be off — and the brand new install is born degraded, because
  // nativeHookEntriesHealthy rejects a managed entry the expected document lacks.
  mkdirSync(join(fx.home, ".claude"), { recursive: true });
  const settingsPath = join(fx.home, ".claude", "settings.json");
  writeFileSync(settingsPath, JSON.stringify({
    hooks: { PreToolUse: [{ hooks: [{ type: "command", command: "/usr/local/bin/caveman shrink-hook" }] }] },
  }, null, 2));
  writeFileSync(join(fx.home, ".claude", "keep.txt"), "unrelated");

  const configDir = fx.env.CAVEMAN_HOME;
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "cloud.json"), JSON.stringify({ think: { shrink: false } }, null, 2));

  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const settings = readFileSync(settingsPath, "utf8");
  assert.doesNotMatch(settings, /shrink-hook/, "a stale shrink entry must be withdrawn, not merged through");
  assert.match(settings, /native-hook claude/);

  // Born healthy, not degraded — otherwise the very next `caveman enable`
  // refuses and the user is told to repair an install nothing broke.
  const doctor = await run(["doctor", "claude"], fx.env);
  assert.equal(JSON.parse(doctor.stdout).state, "installed");

  // Disable withdraws stale Caveman hooks too; restoring the old hook would
  // silently re-enable part of the runtime the user explicitly turned off.
  assert.equal((await run(["disable", "claude"], fx.env)).code, 0);
  assert.doesNotMatch(readFileSync(settingsPath, "utf8"), /shrink-hook/);
});

test("the degraded gate names the repair that actually repairs", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const configDir = fx.env.CAVEMAN_HOME;
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "cloud.json"), JSON.stringify({ think: { shrink: false } }, null, 2));

  // `caveman doctor claude` alone only prints JSON saying `degraded`; nothing in
  // it says how to get out. Pointing at the bare command dead-ends the user.
  const blocked = await run(["enable", "claude"], fx.env);
  assert.equal(blocked.code, 1);
  assert.match(blocked.stderr, /caveman doctor claude --fix/);
});

test("doctor surfaces independently disabled Core without degrading native integration", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const configDir = fx.env.CAVEMAN_HOME;
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "cloud.json"), JSON.stringify({ think: { mode: "compress", core: false } }, null, 2));
  const out = await run(["doctor", "claude"], fx.env);
  assert.equal(out.code, 0, out.stderr);
  const result = JSON.parse(out.stdout);
  assert.equal(result.state, "installed");
  assert.equal(result.core_configured, false);
  assert.equal(result.core_supported, true);
  assert.equal(result.core_active, false);
  assert.equal(result.core_enabled, false);
  assert.equal(result.core_source, "global");
  assert.equal(result.coding_policy, "off");
  assert.equal(result.components.core, false);
  assert.equal(result.components.routing, true);
});

test("doctor reports persisted and environment record modes as Core inactive", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const configDir = fx.env.CAVEMAN_HOME;
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "cloud.json"), JSON.stringify({ think: { mode: "record", core: true } }, null, 2));
  const out = await run(["doctor", "claude"], fx.env);
  assert.equal(out.code, 0, out.stderr);
  const result = JSON.parse(out.stdout);
  assert.equal(result.core_configured, true);
  assert.equal(result.core_supported, true);
  assert.equal(result.core_active, false);
  assert.equal(result.core_enabled, false);
  assert.equal(result.coding_policy, "off");
  assert.equal(result.components.core, false);

  writeFileSync(join(configDir, "cloud.json"), JSON.stringify({ think: { mode: "compress", core: true } }, null, 2));
  const envMode = JSON.parse((await run(["doctor", "claude"], { ...fx.env, CAVEMAN_NATIVE_MODE: "record" })).stdout);
  assert.equal(envMode.core_active, false);
  const envProfile = JSON.parse((await run(["doctor", "claude"], { ...fx.env, CAVEMAN_NATIVE_PROFILE: "record-only" })).stdout);
  assert.equal(envProfile.core_active, false);
});

test("doctor generic reports proxy-only safe subset without lifecycle claims", async () => {
  const fx = fixture();
  const out = await run(["doctor", "generic"], { ...fx.env, CAVE_GATEWAY_URL: "http://127.0.0.1:1" });
  assert.equal(out.code, 0, out.stderr);
  const result = JSON.parse(out.stdout);
  assert.equal(result.integration_depth, "fallback");
  assert.equal(result.components.shared_runtime, true);
  assert.equal(result.components.lifecycle_hooks, false);
  assert.equal(result.capabilities.provider_proxy.supported, true);
  assert.equal(result.capabilities.provider_proxy.active, false);
  assert.equal(result.capabilities.pre_tool.supported, false);
  assert.equal(result.trust, "no host lifecycle hooks");
});

test("doctor requires exact native hook entries, not matching text", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const path = join(fx.home, ".claude", "settings.json");
  const settings = JSON.parse(readFileSync(path, "utf8"));
  settings.hooks.SessionStart = [{ hooks: [{ type: "command", command: "echo native-hook claude", timeout: 30 }] }];
  writeFileSync(path, JSON.stringify(settings, null, 2) + "\n");
  const out = await run(["doctor", "claude"], fx.env);
  assert.notEqual(out.code, 0);
  const result = JSON.parse(out.stdout);
  assert.equal(result.state, "degraded");
  assert.equal(result.components.lifecycle_hooks, false);
});

test("doctor and disable tolerate executable path drift with unchanged hook semantics", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const path = join(fx.home, ".claude", "settings.json");
  // Drift is only tolerated while the relocated files exist (#1137).
  const moved = join(fx.home, "new");
  mkdirSync(join(moved, "caveman", "bin"), { recursive: true });
  mkdirSync(join(moved, "fnm"), { recursive: true });
  for (const file of ["caveman/bin/caveman-proxy", "fnm/node"]) writeFileSync(join(moved, file), "#!/bin/sh\n", { mode: 0o755 });
  for (const file of ["caveman/native-hook-fast.js", "caveman/index.js"]) writeFileSync(join(moved, file), "");
  const settings = JSON.parse(readFileSync(path, "utf8"));
  for (const entries of Object.values(settings.hooks)) {
    for (const entry of entries) {
      const hook = entry.hooks?.[0];
      if (typeof hook?.command === "string" && /native-hook claude|shrink-hook|mem recall-hook/.test(hook.command)) {
        hook.command = hook.command.includes("native-hook claude")
          ? hook.command
              .replace(/^.*?(?=native-hook claude)/, `'${moved}/caveman/bin/caveman-proxy' `)
              .replace(/--adapter\s+.*$/, `--adapter '${moved}/caveman/native-hook-fast.js'`)
          : hook.command.replace(/^.*?(?=shrink-hook|mem recall-hook)/, `'${moved}/fnm/node' '${moved}/caveman/index.js' `);
      }
    }
  }
  writeFileSync(path, JSON.stringify(settings, null, 2) + "\n");

  const doctor = await run(["doctor", "claude"], fx.env);
  assert.equal(doctor.code, 0, doctor.stderr);
  assert.equal(JSON.parse(doctor.stdout).state, "installed");
  // node running npm's `caveman` link, the shape hooks take now, is the same hook.
  writeFileSync(join(moved, "caveman", "bin", "caveman"), "");
  writeFileSync(path, readFileSync(path, "utf8").replaceAll(`${moved}/caveman/index.js`, `${moved}/caveman/bin/caveman`));
  const linked = await run(["doctor", "claude"], fx.env);
  assert.equal(JSON.parse(linked.stdout).state, "installed", linked.stdout);
  const disabled = await run(["disable", "claude"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  assert.doesNotMatch(readFileSync(path, "utf8"), /native-hook claude|shrink-hook|mem recall-hook/);
});

// A managed hook whose executable or --adapter file no longer exists (#1137,
// an nvm Node upgrade removing the versioned directory) is degraded, and
// doctor --fix re-renders it.
for (const [name, rewrite] of [
  ["adapter", (command, dead) => command.replace(/--adapter\s+.*$/, `--adapter '${dead}/native-hook-fast.js'`)],
  ["executable", (command, dead) => command.replace(/^.*?(?=native-hook claude|shrink-hook)/, `'${dead}/bin/${command.includes("shrink-hook") ? "caveman" : "caveman-proxy"}' `)],
]) {
  test(`doctor flags a managed hook whose ${name} no longer exists and --fix re-renders it`, async () => {
    const fx = fixture();
    assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
    const path = join(fx.home, ".claude", "settings.json");
    const dead = join(fx.home, ".nvm", "versions", "node", "v26.9.0");
    const settings = JSON.parse(readFileSync(path, "utf8"));
    for (const entries of Object.values(settings.hooks)) {
      for (const entry of entries) {
        const hook = entry.hooks?.[0];
        if (typeof hook?.command === "string" && /native-hook claude|shrink-hook/.test(hook.command)) {
          hook.command = rewrite(hook.command, dead);
        }
      }
    }
    writeFileSync(path, JSON.stringify(settings, null, 2) + "\n");
    assert.match(readFileSync(path, "utf8"), /v26\.9\.0/);

    const degraded = await run(["doctor", "claude"], fx.env);
    assert.notEqual(degraded.code, 0);
    assert.equal(JSON.parse(degraded.stdout).state, "degraded");

    const fixed = await run(["doctor", "claude", "--fix"], fx.env);
    assert.equal(fixed.code, 0, fixed.stderr);
    const result = JSON.parse(fixed.stdout);
    assert.equal(result.fix.result, "repaired");
    assert.equal(result.state, "installed");
    assert.doesNotMatch(readFileSync(path, "utf8"), /v26\.9\.0/);

    const disabled = await run(["disable", "claude"], fx.env);
    assert.equal(disabled.code, 0, disabled.stderr);
    assert.doesNotMatch(readFileSync(path, "utf8"), /native-hook claude|shrink-hook/);
  });
}

// `brew upgrade` (nvm, fnm, volta alike) deletes the versioned node a bridge
// hook names. The bridge then runs PATH's node, so that alone is not broken and
// is never rewritten (Codex would ask to approve the hooks again); with no
// node on PATH either, doctor flags it and --fix re-renders it.
test("a dangling --node is healthy while PATH has a node, and flagged without one", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const path = join(fx.home, ".claude", "settings.json");
  const dead = join(fx.home, "Cellar", "node", "26.9.0", "bin", "node");
  const settings = JSON.parse(readFileSync(path, "utf8"));
  for (const entries of Object.values(settings.hooks)) {
    for (const entry of entries) {
      const hook = entry.hooks?.[0];
      if (typeof hook?.command === "string" && hook.command.includes("--node")) hook.command = hook.command.replace(/--node\s+.*$/, `--node '${dead}'`);
    }
  }
  const dangling = JSON.stringify(settings, null, 2) + "\n";
  assert.match(dangling, /26\.9\.0/);
  writeFileSync(path, dangling);
  const bin = join(fx.home, "bin");
  const env = { ...fx.env, PATH: bin };
  delete env.NODE;

  symlinkSync(process.execPath, join(bin, "node"));
  const healthy = await run(["doctor", "claude"], env);
  assert.equal(healthy.code, 0, healthy.stdout + healthy.stderr);
  assert.equal(JSON.parse(healthy.stdout).state, "installed");
  assert.equal(readFileSync(path, "utf8"), dangling);

  unlinkSync(join(bin, "node"));
  const degraded = await run(["doctor", "claude"], env);
  assert.notEqual(degraded.code, 0);
  assert.equal(JSON.parse(degraded.stdout).state, "degraded");
  const fixed = await run(["doctor", "claude", "--fix"], env);
  assert.equal(fixed.code, 0, fixed.stderr);
  assert.equal(JSON.parse(fixed.stdout).fix.result, "repaired");
  assert.doesNotMatch(readFileSync(path, "utf8"), /26\.9\.0/);
});

// Homebrew's process.execPath is the versioned Cellar node `brew upgrade`
// deletes; PATH's node is the same binary under a name that survives. fnm's
// per-shell "multishell" links vanish with their shell, so never those.
test("the bridge hook names PATH's node when it is this node, never an fnm multishell link", async () => {
  const nodeArg = (fx) => JSON.parse(readFileSync(join(fx.home, ".claude", "settings.json"), "utf8")).hooks.SessionStart
    .map((entry) => entry.hooks[0].command).find((command) => command.includes("native-hook claude")).match(/--node '([^']+)'$/)?.[1];
  const stable = fixture();
  symlinkSync(process.execPath, join(stable.home, "bin", "node"));
  // npm links `caveman` to its .js entry point, which hooks run with a node.
  renameSync(join(stable.home, "bin", "caveman"), join(stable.home, "caveman.js"));
  symlinkSync(join(stable.home, "caveman.js"), join(stable.home, "bin", "caveman"));
  assert.equal((await run(["enable", "claude"], stable.env)).code, 0);
  assert.equal(nodeArg(stable), join(stable.home, "bin", "node"));
  // shrink-hook runs the caveman script with that node too, and has no fallback.
  const shrink = JSON.parse(readFileSync(join(stable.home, ".claude", "settings.json"), "utf8")).hooks.PreToolUse
    .map((entry) => entry.hooks[0].command).find((command) => command.endsWith(" shrink-hook"));
  assert.equal(shrink, `'${join(stable.home, "bin", "node")}' '${join(stable.home, "bin", "caveman")}' shrink-hook`);

  // A multishell dir links to the node version's install dir, whose `caveman`
  // outlives the shell; the hook must name that one, not the link.
  const fnm = fixture();
  const installation = join(fnm.home, "node-versions", "v24", "installation");
  mkdirSync(join(installation, "bin"), { recursive: true });
  symlinkSync(process.execPath, join(installation, "bin", "node"));
  renameSync(join(fnm.home, "bin", "caveman"), join(installation, "caveman.js"));
  symlinkSync(join(installation, "caveman.js"), join(installation, "bin", "caveman"));
  mkdirSync(join(fnm.home, "fnm_multishells"));
  symlinkSync(installation, join(fnm.home, "fnm_multishells", "4242_1760000000000"));
  const multishell = join(fnm.home, "fnm_multishells", "4242_1760000000000", "bin");
  assert.equal((await run(["enable", "claude"], { ...fnm.env, PATH: `${multishell}:${fnm.env.PATH}` })).code, 0);
  assert.equal(nodeArg(fnm), process.execPath);
  const fnmShrink = JSON.parse(readFileSync(join(fnm.home, ".claude", "settings.json"), "utf8")).hooks.PreToolUse
    .map((entry) => entry.hooks[0].command).find((command) => command.endsWith(" shrink-hook"));
  assert.equal(fnmShrink, `'${process.execPath}' '${join(realpathSync(join(installation, "bin")), "caveman")}' shrink-hook`);
});

// Without a caveman-proxy that bridges hooks, the hook runs its adapter with
// node directly; that node, like the MCP servers' and generated plugins', is
// the same stable name.
test("a hook without the bridge and the MCP servers name PATH's node when it is this node", async () => {
  const fx = fixture();
  const node = join(fx.home, "bin", "node");
  symlinkSync(process.execPath, node);
  writeFileSync(fx.env.CAVEMAN_PROXY_BIN, readFileSync(fx.env.CAVEMAN_PROXY_BIN, "utf8").replace(',"native_hook_bridge_v1"', ""));
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const command = JSON.parse(readFileSync(join(fx.home, ".claude", "settings.json"), "utf8")).hooks.SessionStart
    .map((entry) => entry.hooks[0].command).find((command) => command.includes("native-hook claude"));
  assert.ok(command.startsWith(`'${node}' '`), command);
  for (const server of ["caveman-cloud", "caveman-delegate"]) {
    const installed = await run(["mcp", "install", "codex", "--server", server], fx.env);
    assert.equal(installed.code, 0, installed.stderr);
  }
  const config = readFileSync(join(fx.home, ".codex", "config.toml"), "utf8");
  for (const server of ["caveman-cloud", "caveman-delegate"]) {
    assert.ok(config.includes(`[mcp_servers.${server}]\ncommand = ${JSON.stringify(node)}\n`), config);
  }
});

test("doctor --fix transactionally repairs missing owned hooks and preserves unrelated edits", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const path = join(fx.home, ".claude", "settings.json");
  const settings = JSON.parse(readFileSync(path, "utf8"));
  settings.theme = "later-user-theme";
  settings.hooks.SessionStart = settings.hooks.SessionStart.filter(
    (entry) => !JSON.stringify(entry).includes("native-hook claude"),
  );
  writeFileSync(path, JSON.stringify(settings, null, 2) + "\n");

  const degraded = await run(["doctor", "claude"], fx.env);
  assert.notEqual(degraded.code, 0);
  assert.equal(JSON.parse(degraded.stdout).state, "degraded");

  const fixed = await run(["doctor", "claude", "--fix"], fx.env);
  assert.equal(fixed.code, 0, fixed.stderr);
  const result = JSON.parse(fixed.stdout);
  assert.equal(result.state, "installed");
  assert.equal(result.fix.result, "repaired");
  const repaired = JSON.parse(readFileSync(path, "utf8"));
  assert.equal(repaired.theme, "later-user-theme");
  assert.match(JSON.stringify(repaired.hooks.SessionStart), /native-hook claude/);
  assert.ok(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")));

  const disabled = await run(["disable", "claude"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const restored = JSON.parse(readFileSync(path, "utf8"));
  assert.equal(restored.theme, "later-user-theme");
  assert.doesNotMatch(JSON.stringify(restored), /native-hook claude|shrink-hook/);
});

test("reordered keys in an owned hook entry stay owned (#1437)", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const path = join(fx.home, ".claude", "settings.json");
  const settings = JSON.parse(readFileSync(path, "utf8"));
  const reversed = (obj) => Object.fromEntries(Object.entries(obj).reverse());
  settings.hooks.PreToolUse = settings.hooks.PreToolUse.map((entry) => ({
    ...reversed(entry),
    hooks: entry.hooks.map(reversed),
  }));
  assert.match(JSON.stringify(settings.hooks.PreToolUse), /shrink-hook/);
  writeFileSync(path, JSON.stringify(settings, null, 2) + "\n");

  const doctor = await run(["doctor", "claude"], fx.env);
  assert.equal(doctor.code, 0, doctor.stdout + doctor.stderr);
  assert.equal(JSON.parse(doctor.stdout).state, "installed");

  const disabled = await run(["disable", "claude"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  assert.doesNotMatch(readFileSync(path, "utf8"), /native-hook claude|shrink-hook/);
});

test("doctor --fix refuses owned-value conflicts without partial writes", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const path = join(fx.home, ".claude", "settings.json");
  const settings = JSON.parse(readFileSync(path, "utf8"));
  settings.env.ANTHROPIC_BASE_URL = "https://user-route.example";
  writeFileSync(path, JSON.stringify(settings, null, 2) + "\n");
  const before = readFileSync(path, "utf8");

  const fixed = await run(["doctor", "claude", "--fix"], fx.env);
  assert.notEqual(fixed.code, 0);
  assert.match(fixed.stderr, /changed after enable|refusing destructive disable/i);
  assert.equal(readFileSync(path, "utf8"), before);
  assert.ok(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")));
});

test("disable --all removes every journaled integration and preserves unrelated config", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".claude"), { recursive: true });
  mkdirSync(join(fx.home, ".codex"), { recursive: true });
  const claudePath = join(fx.home, ".claude", "settings.json");
  const codexPath = join(fx.home, ".codex", "config.toml");
  writeFileSync(claudePath, JSON.stringify({ theme: "keep" }) + "\n");
  writeFileSync(codexPath, 'approval_policy = "never"\n');
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  assert.equal((await run(["enable", "codex"], fx.env)).code, 0);

  const out = await run(["disable", "--all"], fx.env);
  assert.equal(out.code, 0, out.stderr);
  assert.match(out.stderr, /Claude Code: native Caveman disabled/);
  assert.match(out.stderr, /OpenAI Codex CLI: native Caveman disabled/);
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")), false);
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "codex.json")), false);
  assert.equal(JSON.parse(readFileSync(claudePath, "utf8")).theme, "keep");
  assert.match(readFileSync(codexPath, "utf8"), /approval_policy = "never"/);
  assert.doesNotMatch(readFileSync(codexPath, "utf8"), /caveman:native/);
});

for (const args of [[], ["claude"], ["--all"]]) {
  test(`disable ${args.join(" ")} clears orphaned Claude profiles without a journal`, async () => {
    const fx = fixture();
    const custom = join(fx.home, "accounts", "work");
    const profiles = [".claude", ".claude-max20", ".claude_max5"].map((name) => join(fx.home, name));
    profiles.push(custom);
    const native = { type: "command", command: "'/deleted/test/bin/caveman-proxy' native-hook claude --adapter '/deleted/test/native-hook-fast.js'" };
    const keep = { type: "command", command: "caveman-blocks hook --harness claude" };
    for (const root of profiles) {
      mkdirSync(root, { recursive: true });
      writeFileSync(join(root, "settings.json"), JSON.stringify({
        theme: "keep", env: { KEEP: "yes", ANTHROPIC_BASE_URL: "http://127.0.0.1:8787/w/claude", _CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL: "1", ANTHROPIC_API_KEY: "sk-ant-preserve" },
        hooks: { SessionStart: [{ matcher: "startup", hooks: [native, keep] }] },
      }));
      writeFileSync(join(root, "settings.local.json"), JSON.stringify({ env: { ANTHROPIC_BASE_URL: "https://gateway.caveman.so/w/claude", ANTHROPIC_AUTH_TOKEN: "cave_live_fixture" } }));
      writeFileSync(join(root, ".claude.json"), JSON.stringify({ mcpServers: { caveman: { command: "/deleted/test/caveman-mcp" }, other: { command: "keep" } } }));
    }
    const alias = join(fx.home, ".claude-alias");
    mkdirSync(alias);
    symlinkSync(join(profiles[0], "settings.json"), join(alias, "settings.json"));
    const env = { ...fx.env, CLAUDE_CONFIG_DIR: custom };
    const out = await run(["disable", ...args], env);
    assert.equal(out.code, 0, out.stderr);
    assert.match(out.stderr, /Restart running Claude sessions/);
    for (const root of profiles) {
      assert.deepEqual(JSON.parse(readFileSync(join(root, "settings.json"), "utf8")), {
        theme: "keep", env: { KEEP: "yes", ANTHROPIC_API_KEY: "sk-ant-preserve" },
        hooks: { SessionStart: [{ matcher: "startup", hooks: [keep] }] },
      });
      assert.deepEqual(JSON.parse(readFileSync(join(root, "settings.local.json"), "utf8")), {});
      assert.deepEqual(JSON.parse(readFileSync(join(root, ".claude.json"), "utf8")), { mcpServers: { other: { command: "keep" } } });
    }
    assert.equal(lstatSync(join(alias, "settings.json")).isSymbolicLink(), true);
    const backupRoot = join(fx.home, ".caveman", "integrations", "backups");
    const backups = readdirSync(backupRoot);
    const manifest = JSON.parse(readFileSync(join(backupRoot, backups[0], "manifest.json"), "utf8"));
    assert.equal(manifest.length, profiles.length * 3, "symlink aliases must be deduplicated");
    assert.match(readFileSync(manifest[0].backup, "utf8"), /caveman/);
    assert.equal((await run(["disable", ...args], env)).code, 0);
    assert.deepEqual(readdirSync(backupRoot), backups, "second disable must make no changes");
  });
}

test("disable discovers a previously enabled custom profile after its journal is lost", async () => {
  const fx = fixture();
  const custom = join(fx.home, "accounts", "work");
  assert.equal((await run(["enable", "claude"], { ...fx.env, CLAUDE_CONFIG_DIR: custom })).code, 0);
  unlinkSync(join(fx.home, ".caveman", "integrations", "claude.json"));
  const out = await run(["disable", "claude"], fx.env);
  assert.equal(out.code, 0, out.stderr);
  assert.doesNotMatch(readFileSync(join(custom, "settings.json"), "utf8"), /ANTHROPIC_BASE_URL|native-hook|shrink-hook/);
  assert.doesNotMatch(readFileSync(join(custom, ".claude.json"), "utf8"), /caveman-mcp/);
});

test("disable preserves foreign routes and MCP registrations while removing only runtime hooks", async () => {
  const fx = fixture();
  const root = join(fx.home, ".claude-work");
  mkdirSync(root);
  const env = { ANTHROPIC_BASE_URL: "https://other.example/v1", _CLAUDE_CODE_ASSUME_FIRST_PARTY_BASE_URL: "0", ANTHROPIC_API_KEY: "sk-ant-preserve" };
  writeFileSync(join(root, "settings.json"), `// user comment\n${JSON.stringify({ env, hooks: { PreToolUse: [{ hooks: [{ type: "command", command: "caveman shrink-hook" }] }] } })}`);
  const mcp = '{"mcpServers":{"caveman":{"command":"my-custom-server"}}}\n';
  writeFileSync(join(root, ".claude.json"), mcp);
  const out = await run(["disable", "claude"], fx.env);
  assert.equal(out.code, 0, out.stderr);
  assert.deepEqual(JSON.parse(readFileSync(join(root, "settings.json"), "utf8")), { env });
  assert.equal(readFileSync(join(root, ".claude.json"), "utf8"), mcp);
});

test("disable preflights every file Caveman wrote, names one it cannot read, and skips unreadable files it never wrote", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const settingsPath = join(fx.home, ".claude", "settings.json");
  const installed = readFileSync(settingsPath, "utf8");
  const journalPath = join(fx.home, ".caveman", "integrations", "claude.json");
  // A file Caveman wrote that no longer parses stops disable before any write.
  const mcpPath = join(fx.home, ".claude.json");
  const mcp = readFileSync(mcpPath, "utf8");
  writeFileSync(mcpPath, '{"mcpServers":');
  const refused = await run(["disable", "claude"], fx.env);
  assert.notEqual(refused.code, 0);
  assert.ok(refused.stderr.includes(`${mcpPath} is not valid JSON`), refused.stderr);
  assert.equal(readFileSync(settingsPath, "utf8"), installed);
  assert.ok(existsSync(journalPath));
  writeFileSync(mcpPath, mcp);
  // Files Caveman never wrote, empty or not JSON: Claude Code cannot read them
  // either, so they hold no hook to remove and must not block the undo.
  writeFileSync(join(fx.home, ".claude", "settings.local.json"), "");
  const bad = join(fx.home, ".claude-broken");
  mkdirSync(bad);
  writeFileSync(join(bad, "settings.json"), "not json at all");
  const out = await run(["disable", "claude"], fx.env);
  assert.equal(out.code, 0, out.stderr);
  assert.match(out.stderr, /left \S*\.claude-broken\/settings\.json as is: it is not a JSON object/);
  assert.equal(existsSync(settingsPath), false);
  assert.equal(existsSync(mcpPath), false);
  assert.equal(readFileSync(join(bad, "settings.json"), "utf8"), "not json at all");
  assert.equal(existsSync(journalPath), false);
});

test("native and shared fixtures isolate inherited Claude profiles from enable and disable", async () => {
  const external = mkdtempSync(join(tmpdir(), "cave-real-profile-"));
  const path = join(external, "settings.json");
  const original = '{"env":{"ANTHROPIC_BASE_URL":"https://keep.example"}}\n';
  writeFileSync(path, original);
  const before = process.env.CLAUDE_CONFIG_DIR;
  let shared;
  try {
    process.env.CLAUDE_CONFIG_DIR = external;
    const fx = fixture();
    shared = isolatedCliEnv({ PATH: fx.env.PATH, CAVEMAN_MCP_BIN: fx.env.CAVEMAN_MCP_BIN, CAVEMAN_PROXY_BIN: fx.env.CAVEMAN_PROXY_BIN });
    for (const env of [fx.env, shared.env]) {
      assert.equal((await run(["enable", "claude"], env)).code, 0);
      assert.equal((await run(["disable"], env)).code, 0);
      assert.equal(readFileSync(path, "utf8"), original);
    }
  } finally {
    if (before === undefined) delete process.env.CLAUDE_CONFIG_DIR;
    else process.env.CLAUDE_CONFIG_DIR = before;
    shared?.cleanup();
    rmSync(external, { recursive: true, force: true });
  }
});

test("doctor --fix upgrades a stale native pack journal without losing later user edits", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const settingsPath = join(fx.home, ".claude", "settings.json");
  const settings = JSON.parse(readFileSync(settingsPath, "utf8"));
  settings.later = "preserve-through-upgrade";
  writeFileSync(settingsPath, JSON.stringify(settings, null, 2) + "\n");
  const journalPath = join(fx.home, ".caveman", "integrations", "claude.json");
  const journal = JSON.parse(readFileSync(journalPath, "utf8"));
  journal.pack_version = "0.9.0";
  writeFileSync(journalPath, JSON.stringify(journal, null, 2) + "\n");

  const stale = await run(["doctor", "claude"], fx.env);
  assert.notEqual(stale.code, 0);
  const staleStatus = JSON.parse(stale.stdout);
  assert.equal(staleStatus.state, "degraded");
  assert.equal(staleStatus.pack_current, false);
  assert.equal(staleStatus.pack_version, "0.9.0");

  const fixed = await run(["doctor", "claude", "--fix"], fx.env);
  assert.equal(fixed.code, 0, fixed.stderr);
  const fixedStatus = JSON.parse(fixed.stdout);
  assert.equal(fixedStatus.state, "installed");
  assert.equal(fixedStatus.pack_current, true);
  assert.equal(fixedStatus.fix.result, "repaired");
  assert.equal(JSON.parse(readFileSync(settingsPath, "utf8")).later, "preserve-through-upgrade");
});

test("concurrent native installer lock refuses mutation before touching host config", async () => {
  const fx = fixture();
  const lock = join(fx.home, ".caveman", "integrations", ".lock-claude");
  mkdirSync(lock, { recursive: true });
  const out = await run(["enable", "claude"], fx.env);
  assert.notEqual(out.code, 0);
  assert.match(out.stderr, /integration change already running for claude/);
  assert.equal(existsSync(join(fx.home, ".claude", "settings.json")), false);
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")), false);
});

test("native installer reclaims a lock owned by a dead process", async () => {
  const fx = fixture();
  const lock = join(fx.home, ".caveman", "integrations", ".lock-claude");
  mkdirSync(lock, { recursive: true });
  writeFileSync(join(lock, "owner.json"), JSON.stringify({ pid: 99999999, token: "dead", started_at: "2026-01-01T00:00:00.000Z" }) + "\n");
  const out = await run(["enable", "claude"], fx.env);
  assert.equal(out.code, 0, out.stderr);
  assert.match(out.stderr, /reclaimed stale integration lock for claude/);
  assert.ok(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")));
  assert.equal(existsSync(lock), false);
});

test("doctor --fix recovers an interrupted partial install before enabling cleanly", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const integrations = join(fx.home, ".caveman", "integrations");
  const journalPath = join(integrations, "claude.json");
  const pendingPath = join(integrations, ".pending-claude.json");
  const journal = JSON.parse(readFileSync(journalPath, "utf8"));
  writeFileSync(pendingPath, JSON.stringify(journal, null, 2) + "\n");
  unlinkSync(journalPath);
  // Simulate death after first host write: settings installed, MCP file untouched.
  unlinkSync(join(fx.home, ".claude.json"));

  const broken = await run(["doctor", "claude"], fx.env);
  assert.notEqual(broken.code, 0);
  const brokenStatus = JSON.parse(broken.stdout);
  assert.equal(brokenStatus.state, "degraded");
  assert.equal(brokenStatus.transaction_pending, true);

  const fixed = await run(["doctor", "claude", "--fix"], fx.env);
  assert.equal(fixed.code, 0, fixed.stderr);
  assert.match(fixed.stderr, /recovered interrupted claude integration change/);
  const status = JSON.parse(fixed.stdout);
  assert.equal(status.state, "installed");
  assert.equal(status.transaction_pending, false);
  assert.equal(existsSync(pendingPath), false);
  assert.ok(existsSync(journalPath));
  assert.match(readFileSync(join(fx.home, ".claude", "settings.json"), "utf8"), /native-hook claude/);
  assert.match(readFileSync(join(fx.home, ".claude.json"), "utf8"), /caveman-mcp/);
});

test("doctor --fix rolls back an interrupted install even when host binary disappeared", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const integrations = join(fx.home, ".caveman", "integrations");
  const journalPath = join(integrations, "claude.json");
  const pendingPath = join(integrations, ".pending-claude.json");
  writeFileSync(pendingPath, readFileSync(journalPath));
  unlinkSync(journalPath);
  unlinkSync(join(fx.home, ".claude.json"));
  unlinkSync(join(fx.home, "bin", "claude"));

  const fixed = await run(["doctor", "claude", "--fix"], { ...fx.env, PATH: join(fx.home, "bin") });
  assert.notEqual(fixed.code, 0, "host remains unavailable after safe rollback");
  assert.match(fixed.stderr, /recovered interrupted claude integration change/);
  const status = JSON.parse(fixed.stdout);
  assert.equal(status.state, "unavailable");
  assert.equal(status.fix.result, "recovered");
  assert.equal(status.transaction_pending, false);
  assert.equal(existsSync(pendingPath), false);
  assert.equal(existsSync(journalPath), false);
  assert.equal(existsSync(join(fx.home, ".claude", "settings.json")), false);
});

test("enable/disable hermes installs native lifecycle pack and preserves unrelated YAML drift", async () => {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  mkdirSync(hermesHome, { recursive: true });
  const configPath = join(hermesHome, "config.yaml");
  writeFileSync(configPath, [
    "model:",
    "  default: gpt-5.5",
    "  provider: openai-codex",
    "  api_mode: codex_responses",
    "  base_url: https://chatgpt.com/backend-api/codex",
    "plugins:",
    "  enabled:",
    "    - keep_plugin",
    "mcp_servers:",
    "  keep:",
    "    command: keep-mcp",
    "",
  ].join("\n"));
  const env = { ...fx.env, HERMES_HOME: hermesHome };

  const enabled = await run(["enable", "hermes"], env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const installed = readFileSync(configPath, "utf8");
  assert.match(installed, /caveman:native-hermes-routing/);
  // openai-codex is a named OAuth provider: rewriting it to the generic custom
  // provider drops its credential and its codex_responses transport, which is
  // the 401 in #1391. Keep the provider and use the proxy's ChatGPT handler,
  // which takes its suffix verbatim (so no "/v1").
  assert.match(installed, /provider: openai-codex/);
  assert.doesNotMatch(installed, /provider: "custom"/);
  assert.match(installed, /base_url: "http:\/\/127\.0\.0\.1:8787\/chatgpt"/);
  assert.match(installed, /api_mode: codex_responses/);
  assert.match(installed, /caveman_native/);
  assert.match(installed, /caveman-native/);
  const pluginDir = join(hermesHome, "plugins", "caveman_native");
  assert.match(readFileSync(join(pluginDir, "plugin.yaml"), "utf8"), /pre_llm_call/);
  const plugin = readFileSync(join(pluginDir, "__init__.py"), "utf8");
  assert.match(plugin, /native-hook/);
  assert.match(plugin, /"task_continuation": _task_continuation\(user_message\)/);
  assert.match(plugin, /ctx\.register_hook\("pre_tool_call"/);
  assertHidesChildWindowsPython(plugin, "hermes native plugin");
  const compiled = spawnSync("python3", ["-m", "py_compile", join(pluginDir, "__init__.py")], {
    env: { ...env, PYTHONPYCACHEPREFIX: join(fx.home, "pycache") },
    encoding: "utf8",
  });
  assert.equal(compiled.status, 0, compiled.stderr);
  const journal = JSON.parse(readFileSync(join(fx.home, ".caveman", "integrations", "hermes.json"), "utf8"));
  assert.equal(journal.operations.find((operation) => operation.kind === "hermes-config").owned.route, "http://127.0.0.1:8787/chatgpt");
  const status = await run(["doctor", "hermes"], env);
  assert.equal(status.code, 0, status.stderr);
  assert.equal(JSON.parse(status.stdout).components.routing, true);

  writeFileSync(configPath, `${installed}# later user setting\n`);
  const disabled = await run(["disable", "hermes"], env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const restored = readFileSync(configPath, "utf8");
  assert.match(restored, /provider: openai-codex/);
  assert.match(restored, /base_url: https:\/\/chatgpt\.com\/backend-api\/codex/);
  assert.match(restored, /keep_plugin/);
  assert.match(restored, /command: keep-mcp/);
  assert.match(restored, /# later user setting/);
  assert.doesNotMatch(restored, /caveman:native-hermes|caveman_native|caveman-native/);
  assert.equal(existsSync(pluginDir), false);
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "hermes.json")), false);
});

test("enable/disable hermes rewrites an ordinary provider to the generic Caveman route", async () => {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  mkdirSync(hermesHome, { recursive: true });
  const configPath = join(hermesHome, "config.yaml");
  writeFileSync(configPath, [
    "model:",
    "  default: gpt-5.5",
    "  provider: openai",
    "  base_url: https://api.openai.com/v1",
    "",
  ].join("\n"));
  const env = { ...fx.env, HERMES_HOME: hermesHome };

  const enabled = await run(["enable", "hermes"], env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const installed = readFileSync(configPath, "utf8");
  // Not a named OAuth provider, so nothing to preserve: the generic route stands.
  assert.match(installed, /provider: "custom"/);
  assert.match(installed, /base_url: "http:\/\/127\.0\.0\.1:8787\/w\/hermes\/v1"/);
  const journal = JSON.parse(readFileSync(join(fx.home, ".caveman", "integrations", "hermes.json"), "utf8"));
  assert.equal(journal.operations.find((operation) => operation.kind === "hermes-config").owned.route, "http://127.0.0.1:8787/w/hermes/v1");
  const status = await run(["doctor", "hermes"], env);
  assert.equal(status.code, 0, status.stderr);
  assert.equal(JSON.parse(status.stdout).components.routing, true);

  assert.equal((await run(["disable", "hermes"], env)).code, 0);
  const restored = readFileSync(configPath, "utf8");
  assert.match(restored, /provider: openai/);
  assert.match(restored, /base_url: https:\/\/api\.openai\.com\/v1/);
  assert.doesNotMatch(restored, /caveman:native-hermes|caveman_native|caveman-native/);
});

// #1405: Hermes itself writes a `%YAML 1.1` / `---` document header and
// two-space sequence items. Every fixture above uses neither, which is why
// both writer defects shipped. A config in Hermes's own shape must survive.
//
// Asserted structurally rather than through a YAML library: the CLI ships
// zero runtime dependencies and no parser is declared for the test runners
// either, so a parser-backed assertion would silently skip where it matters.
// These are the two exact rules the reported parser errors name.
test("enable/disable hermes keeps a %YAML header and two-space list items valid", async () => {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  mkdirSync(hermesHome, { recursive: true });
  const configPath = join(hermesHome, "config.yaml");
  const original = [
    "%YAML 1.1",
    "---",
    "platforms:",
    "  telegram:",
    "    enabled: false",
    "plugins:",
    "  enabled:",
    "  - herdr-agent-state",
    "_config_version: 52",
    "",
  ].join("\n");
  writeFileSync(configPath, original);
  const env = { ...fx.env, HERMES_HOME: hermesHome };

  const enabled = await run(["enable", "hermes"], env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const installed = readFileSync(configPath, "utf8");
  const lines = installed.split("\n");

  // Defect 1: `model:` was unshifted to index 0, putting it ABOVE the
  // directive. A directive after content is a second document —
  // "ComposerError: expected a single document in the stream".
  assert.equal(lines[0], "%YAML 1.1", `%YAML must stay first:\n${installed}`);
  assert.equal(lines[1], "---", `--- must stay second:\n${installed}`);
  const modelAt = lines.indexOf("model:");
  assert.ok(modelAt > 1, `model: must be inserted after the header:\n${installed}`);

  // Defect 2: the entry took a fixed four-space indent in a list whose
  // siblings use two — "ParserError: expected <block end>, but found '-'".
  const enabledAt = lines.indexOf("  enabled:");
  assert.ok(enabledAt > 0, installed);
  const indents = [];
  for (let i = enabledAt + 1; i < lines.length; i++) {
    const line = lines[i];
    const item = line.match(/^(\s+)- \S/);
    if (item) { indents.push(item[1].length); continue; }
    if (/^\s*#/.test(line) || line.trim() === "") continue;
    break; // a key at any depth ends the sequence under `enabled:`
  }
  assert.equal(indents.length, 2, `both plugin entries expected under enabled:\n${installed}`);
  assert.equal(new Set(indents).size, 1, `sibling items must share one indent, got ${indents}:\n${installed}`);

  // The routing values still have to land where Hermes reads them.
  assert.match(installed, /^  provider: "custom"$/m);
  assert.match(installed, /^  base_url: "http:\/\/127\.0\.0\.1:8787\/w\/hermes\/v1"$/m);
  assert.match(installed, /^    - caveman_native$|^  - caveman_native$/m);
  // Unrelated user content is untouched.
  assert.match(installed, /^_config_version: 52$/m);
  assert.match(installed, /^  - herdr-agent-state$/m);

  // Reversible: disable restores the user's document exactly.
  assert.equal((await run(["disable", "hermes"], env)).code, 0);
  assert.equal(readFileSync(configPath, "utf8"), original);
});

// #1486: the route scan matched a hardcoded `^  (provider|base_url):`, so a
// valid `model:` block whose children use four spaces matched NOTHING. The old
// provider was left in place and the two-space routing block was spliced in
// above it, leaving the four-space line nested under the new `base_url` scalar
// — a document PyYAML rejects. caveman corrupted a config it was asked to
// extend, and the user's provider was never actually replaced.
//
// Structural assertions again, for the reason the #1405 test gives: no YAML
// parser is declared for either runner.
test("enable/disable hermes writes the route at the model block's own indent", async () => {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  mkdirSync(hermesHome, { recursive: true });
  const configPath = join(hermesHome, "config.yaml");
  // The reporter's fixture, verbatim.
  const original = ["model:", "    provider: openai-codex", ""].join("\n");
  writeFileSync(configPath, original);
  const env = { ...fx.env, HERMES_HOME: hermesHome };

  const enabled = await run(["enable", "hermes"], env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const installed = readFileSync(configPath, "utf8");

  // openai-codex is a named OAuth provider, so it is kept and routed at /chatgpt.
  assert.match(installed, /^ {4}provider: openai-codex$/m, installed);
  assert.match(installed, /^ {4}base_url: "http:\/\/127\.0\.0\.1:8787\/chatgpt"$/m, installed);
  // The defect's signature: the user's provider surviving BELOW our block, so
  // model: ends up with two provider keys and one of them nested under a
  // scalar. Exactly one direct child of model: may name provider.
  const lines = installed.split("\n");
  const modelAt = lines.indexOf("model:");
  assert.ok(modelAt >= 0, installed);
  const childIndents = [];
  let providers = 0;
  for (let i = modelAt + 1; i < lines.length; i++) {
    const line = lines[i];
    if (line.trim() === "" || /^\s*#/.test(line)) continue;
    const indent = line.length - line.replace(/^[ \t]*/, "").length;
    if (indent === 0) break; // next top-level key
    childIndents.push(indent);
    if (/^ {4}provider\s*:/.test(line)) providers++;
  }
  assert.equal(providers, 1, `model: must carry exactly one provider key:\n${installed}`);
  assert.equal(new Set(childIndents).size, 1,
    `every child of model: must share one indent, got ${childIndents}:\n${installed}`);
  // And that one indent is the document's four, not the writer's old two. The
  // marker comments ride along at the same width.
  assert.equal(childIndents[0], 4, `model: children must stay at four spaces:\n${installed}`);
  assert.match(installed, /^ {4}# >>> caveman:native-hermes-routing$/m, installed);
  assert.match(installed, /^ {4}# <<< caveman:native-hermes-routing$/m, installed);

  const status = await run(["doctor", "hermes"], env);
  assert.equal(status.code, 0, status.stderr);
  assert.equal(JSON.parse(status.stdout).components.routing, true);

  // Reversible: disable restores the four-space document exactly.
  assert.equal((await run(["disable", "hermes"], env)).code, 0);
  assert.equal(readFileSync(configPath, "utf8"), original);
});

// #1486, the measurement edge: topLevelSection ends a block at the next
// unquoted top-level key, so a document-end marker sits INSIDE the model span
// at indent 0. Deriving the child indent as a plain minimum over the span would
// read 0 there and emit `provider:`/`base_url:` at top level, outside model: —
// a worse corruption than the four-space bug. The route keys must stay under
// model: at the indent its real children use.
test("enable/disable hermes measures the model indent past a document-end marker", async () => {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  mkdirSync(hermesHome, { recursive: true });
  const configPath = join(hermesHome, "config.yaml");
  const original = ["model:", "  provider: openai", "..." , ""].join("\n");
  writeFileSync(configPath, original);
  const env = { ...fx.env, HERMES_HOME: hermesHome };

  const enabled = await run(["enable", "hermes"], env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const installed = readFileSync(configPath, "utf8");

  // Indented under model:, never at column 0.
  assert.match(installed, /^ {2}provider: "custom"$/m, installed);
  assert.match(installed, /^ {2}base_url: "http:\/\/127\.0\.0\.1:8787\/w\/hermes\/v1"$/m, installed);
  assert.doesNotMatch(installed, /^provider:/m, `provider must not escape model::\n${installed}`);
  assert.doesNotMatch(installed, /^base_url:/m, `base_url must not escape model::\n${installed}`);

  assert.equal((await run(["disable", "hermes"], env)).code, 0);
  assert.equal(readFileSync(configPath, "utf8"), original);
});

// #1529 review: topLevelSection ends a block only at the next UNQUOTED
// top-level key, so a quoted top-level section and all of its children sit
// inside the reported model span. Measuring over that tail read another
// section's layout as model's own — and with narrower children it produced the
// very corruption #1486 is about, in a document the old hardcoded writer
// handled correctly. model's own children end at the first indent-0 line.
test("enable/disable hermes ignores a quoted top-level section when measuring", async () => {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  mkdirSync(hermesHome, { recursive: true });
  const configPath = join(hermesHome, "config.yaml");
  // `x` is ONE space deep: a plain minimum over the span would measure 1.
  const original = ["model:", "  provider: openai", '"other":', " x: y", ""].join("\n");
  writeFileSync(configPath, original);
  const env = { ...fx.env, HERMES_HOME: hermesHome };

  const enabled = await run(["enable", "hermes"], env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const installed = readFileSync(configPath, "utf8");

  // Measured from model's own child, so two — not one, and not zero.
  assert.match(installed, /^ {2}provider: "custom"$/m, installed);
  assert.match(installed, /^ {2}base_url: "http:\/\/127\.0\.0\.1:8787\/w\/hermes\/v1"$/m, installed);
  assert.doesNotMatch(installed, /^ {1}provider:/m, `route must not take the foreign section's indent:\n${installed}`);
  // The old route is REPLACED, not left below the new block.
  assert.doesNotMatch(installed, /provider: openai$/m, `the original provider must be replaced:\n${installed}`);
  // The foreign section is untouched.
  assert.match(installed, /^"other":$/m, installed);
  assert.match(installed, /^ x: y$/m, installed);

  assert.equal((await run(["disable", "hermes"], env)).code, 0);
  assert.equal(readFileSync(configPath, "utf8"), original);
});

// #1529 review: YAML indents comments independently of the scalar above them,
// so an indented comment after a route key is not a value continuation. The
// multiline guard refused on one, rejecting a config it rewrites perfectly.
test("enable hermes treats an indented comment as no continuation", async () => {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  mkdirSync(hermesHome, { recursive: true });
  const configPath = join(hermesHome, "config.yaml");
  const original = ["model:", "  provider: openai", "    # model choice", "  base_url: https://api.openai.com/v1", ""].join("\n");
  writeFileSync(configPath, original);
  const env = { ...fx.env, HERMES_HOME: hermesHome };

  const enabled = await run(["enable", "hermes"], env);
  assert.equal(enabled.code, 0, `an indented comment must not refuse the install: ${enabled.stderr}`);
  const installed = readFileSync(configPath, "utf8");
  assert.match(installed, /^ {2}provider: "custom"$/m, installed);
  assert.match(installed, /^ {2}base_url: "http:\/\/127\.0\.0\.1:8787\/w\/hermes\/v1"$/m, installed);

  assert.equal((await run(["disable", "hermes"], env)).code, 0);
  assert.equal(readFileSync(configPath, "utf8"), original);
});

// An empty inline `enabled: []` is what Hermes itself writes for "no plugins",
// and it is safe to turn into block form: there is no user entry to preserve.
// Anything non-empty stays refused, because keeping arbitrary flow-sequence
// items byte-exact needs a YAML parser.
test("enable/disable hermes accepts an empty inline plugins.enabled list", async () => {
  for (const comment of ["", " # none yet"]) {
    const fx = fixture();
    const hermesHome = join(fx.home, ".hermes");
    mkdirSync(hermesHome, { recursive: true });
    const configPath = join(hermesHome, "config.yaml");
    const original = [
      "model:",
      "  provider: openai",
      "  base_url: https://api.openai.com/v1",
      "plugins:",
      `  enabled: []${comment}`,
      "  disabled:",
      "    - other_plugin",
      "mcp_servers:",
      "  keep:",
      "    command: keep-mcp",
      "",
    ].join("\n");
    writeFileSync(configPath, original);
    const env = { ...fx.env, HERMES_HOME: hermesHome };

    const enabled = await run(["enable", "hermes"], env);
    assert.equal(enabled.code, 0, enabled.stderr);
    const installed = readFileSync(configPath, "utf8");
    assert.doesNotMatch(installed, /enabled:\s*\[/, installed);
    assert.equal(installed.match(/^\s*- caveman_native$/gm)?.length, 1, installed);
    assert.match(installed, /^ {2}disabled:\n {4}- other_plugin$/m, installed);
    assert.match(installed, /^ {2}keep:\n {4}command: keep-mcp$/m, installed);
    if (comment) assert.match(installed, /^ {2}enabled:\s*# none yet$/m, installed);

    // A second enable must not stack a second entry or rewrite the file.
    const again = await run(["enable", "hermes"], env);
    assert.equal(again.code, 0, again.stderr);
    assert.equal(readFileSync(configPath, "utf8"), installed);

    assert.equal((await run(["disable", "hermes"], env)).code, 0);
    assert.equal(readFileSync(configPath, "utf8"), original, "disable must put the empty inline list back");
  }
});

test("enable hermes still refuses a non-empty inline plugins.enabled list", async () => {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  mkdirSync(hermesHome, { recursive: true });
  const configPath = join(hermesHome, "config.yaml");
  const original = ["plugins:", "  enabled: [keep_plugin]", ""].join("\n");
  writeFileSync(configPath, original);

  const enabled = await run(["enable", "hermes"], { ...fx.env, HERMES_HOME: hermesHome });
  assert.notEqual(enabled.code, 0);
  assert.match(enabled.stderr, /inline YAML/);
  assert.equal(readFileSync(configPath, "utf8"), original);
});

// #1529 review, the one that mattered most: hermesNativeMutations keyed its
// map with a hardcoded `^  ([^:]+):`, which on a four-space line captures
// "  provider". previous.provider was therefore undefined, refuseOwnEndpoint
// got an undefined endpoint and returned without refusing — so the guard that
// stops Caveman replacing a user's private gateway, and sending its requests
// and key to the provider's public API, silently did not fire for any config
// that did not use exactly two spaces.
test("enable hermes still refuses a private endpoint at a non-two-space indent", async () => {
  for (const indent of ["  ", "    "]) {
    const fx = fixture();
    const hermesHome = join(fx.home, ".hermes");
    mkdirSync(hermesHome, { recursive: true });
    const configPath = join(hermesHome, "config.yaml");
    const original = ["model:", `${indent}provider: custom`, `${indent}base_url: https://gateway.internal.example/v1`, ""].join("\n");
    writeFileSync(configPath, original);
    const env = { ...fx.env, HERMES_HOME: hermesHome };

    const enabled = await run(["enable", "hermes"], env);
    assert.notEqual(enabled.code, 0, `${indent.length}-space private endpoint must be refused: ${enabled.stdout}`);
    assert.match(enabled.stderr + enabled.stdout, /its own endpoint/,
      `${indent.length}-space: refuseOwnEndpoint must see the real base_url`);
    assert.match(enabled.stderr + enabled.stdout, /gateway\.internal\.example/,
      `${indent.length}-space: the refusal must name the endpoint it protected`);
    // Refusing writes nothing.
    assert.equal(readFileSync(configPath, "utf8"), original, `${indent.length}-space rewrote the config`);
    assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "hermes.json")), false, `${indent.length}-space`);
  }
});

// #1486, the other half: a shape the lexical writer cannot place exactly must
// be refused BEFORE any integration file is written, not rewritten on a guess.
// The reporter named both of these as reaching the same writer.
test("enable hermes refuses a model block it cannot rewrite exactly", async () => {
  for (const [label, config, expected] of [
    ["multiline route value", "model:\n  base_url: >\n    http://example.test/v1\n", /multiline value/],
    ["tab-indented block", "model:\n\tprovider: openai\n", /indented with tabs/],
  ]) {
    const fx = fixture();
    const hermesHome = join(fx.home, ".hermes");
    mkdirSync(hermesHome, { recursive: true });
    const configPath = join(hermesHome, "config.yaml");
    writeFileSync(configPath, config);
    const env = { ...fx.env, HERMES_HOME: hermesHome };

    const enabled = await run(["enable", "hermes"], env);
    assert.notEqual(enabled.code, 0, `${label} must not install: ${enabled.stdout}`);
    assert.match(enabled.stderr + enabled.stdout, expected, label);
    // The refusal leaves the user's document and the journal alone.
    assert.equal(readFileSync(configPath, "utf8"), config, `${label} rewrote the config`);
    assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "hermes.json")), false, label);
  }
});

// #1410: ownership used to be keyed on the literal comment-delimited blocks we
// wrote. A YAML round-trip that changes no value at all — an editor, a config
// manager, `yaml.safe_dump(yaml.safe_load(...))` — drops those comments and
// renormalises quoting, and every check read the install as gone: `doctor`
// reported `degraded` and `disable` refused, so the user could not uninstall.
//
// The documents below are what PyYAML 6 actually emits for the config this
// suite's own `enable` writes; that was confirmed against a real parser, and is
// reproduced literally here because the CLI ships zero runtime dependencies and
// neither test runner declares a YAML parser — a parser-backed assertion would
// silently skip on exactly the runners that matter.
const HERMES_ROUND_TRIPPED = (command) => [
  "model:",
  "  default: gpt-5.5",
  "  provider: custom",
  "  base_url: http://127.0.0.1:8787/w/hermes/v1",
  "platforms:",
  "  telegram:",
  "    enabled: false",
  "plugins:",
  "  enabled:",
  "  - caveman_native",
  "  - herdr-agent-state",
  "mcp_servers:",
  "  caveman-native:",
  `    command: ${command}`,
  "    enabled: true",
  "  keep:",
  "    command: keep-mcp",
  "    enabled: true",
  "_config_version: 52",
  "",
].join("\n");

const HERMES_USER_CONFIG = [
  "%YAML 1.1",
  "---",
  "# Hermes configuration",
  "model:",
  "  default: gpt-5.5",
  "  provider: openai",
  "  base_url: https://api.openai.com/v1",
  "platforms:",
  "  telegram:",
  "    enabled: false",
  "plugins:",
  "  enabled:",
  "  - herdr-agent-state",
  "mcp_servers:",
  "  keep:",
  "    command: keep-mcp",
  "    enabled: true",
  "_config_version: 52",
  "",
].join("\n");

function hermesFixture(extraEnv = {}) {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  mkdirSync(hermesHome, { recursive: true });
  const configPath = join(hermesHome, "config.yaml");
  writeFileSync(configPath, HERMES_USER_CONFIG);
  return { fx, configPath, env: { ...fx.env, HERMES_HOME: hermesHome, ...extraEnv } };
}

function journalledMcpCommand(home) {
  const journal = JSON.parse(readFileSync(join(home, ".caveman", "integrations", "hermes.json"), "utf8"));
  const block = journal.operations.find((operation) => operation.kind === "hermes-config").owned.mcp_block;
  return JSON.parse(/command: (".*")$/m.exec(block)[1]);
}

test("hermes ownership survives a YAML round-trip that changes no value", async () => {
  const { fx, configPath, env } = hermesFixture();
  assert.equal((await run(["enable", "hermes"], env)).code, 0);
  const command = journalledMcpCommand(fx.home);

  // Same values, no markers, renormalised quoting — the #1410 report exactly.
  writeFileSync(configPath, HERMES_ROUND_TRIPPED(command));

  const status = await run(["doctor", "hermes"], env);
  assert.equal(status.code, 0, status.stderr);
  const doctor = JSON.parse(status.stdout);
  assert.equal(doctor.state, "installed", `reserialised config must still read as installed:\n${status.stdout}`);
  assert.equal(doctor.components.routing, true);
  assert.equal(doctor.components.mcp_recovery, true);

  // ... and disable must still be able to undo it, removing only what we own.
  const disabled = await run(["disable", "hermes"], env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const restored = readFileSync(configPath, "utf8");
  assert.match(restored, /^  provider: openai$/m);
  assert.match(restored, /^  base_url: https:\/\/api\.openai\.com\/v1$/m);
  assert.doesNotMatch(restored, /caveman:native-hermes|caveman_native|caveman-native/);
  // Every unrelated sibling the user had stays where it was.
  assert.match(restored, /^  - herdr-agent-state$/m);
  assert.match(restored, /^    command: keep-mcp$/m);
  assert.match(restored, /^_config_version: 52$/m);
  assert.match(restored, /^    enabled: false$/m);
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "hermes.json")), false);
});

// #1442 adopted an exact, plugins-scoped membership reader with Hermes's own
// disabled-first precedence. Ownership and loadability are two different
// questions, though, and must not share one answer. A user who ALSO lists
// caveman_native under plugins.disabled has not taken OUR entry out of
// plugins.enabled, so disable still owns it and must still undo the install.
// Answering the ownership question with the disabled-first reader makes
// hermesPluginOwned false and disable throw "Hermes plugin block changed after
// enable; refusing destructive disable" — the #1410 trap again, from the other
// side: a config the user can no longer uninstall through caveman.
test("hermes ownership survives a user-added plugins.disabled entry on a reserialised config", async () => {
  const { fx, configPath, env } = hermesFixture();
  assert.equal((await run(["enable", "hermes"], env)).code, 0);
  const command = journalledMcpCommand(fx.home);

  // The #1410 round-trip (markers gone, so ownership is proved by value) plus
  // the user switching the plugin off the Hermes way.
  const reserialised = HERMES_ROUND_TRIPPED(command)
    .replace("plugins:\n  enabled:\n", "plugins:\n  disabled:\n  - caveman_native\n  enabled:\n");
  assert.match(reserialised, /^  disabled:$/m, "the probe must actually add a disabled list");
  writeFileSync(configPath, reserialised);

  const disabled = await run(["disable", "hermes"], env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const restored = readFileSync(configPath, "utf8");

  // Our enabled entry and our MCP server are gone; the user's own disabled
  // line is theirs and stays, so exactly one mention of the name is left.
  assert.equal((restored.match(/caveman_native/g) ?? []).length, 1,
    `only the user's own plugins.disabled entry may remain:\n${restored}`);
  assert.match(restored, /^  disabled:\n  - caveman_native$/m, "the user's own line must survive untouched");
  assert.doesNotMatch(restored, /caveman-native/, "our MCP server must be gone");
  assert.match(restored, /^  provider: openai$/m, "routing must be restored");
  assert.match(restored, /^  - herdr-agent-state$/m, "the user's other plugin must survive");
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "hermes.json")), false);
});

test("hermes disable still refuses a reserialised config whose owned values moved", async () => {
  for (const [label, mutate] of [
    ["an owned value changed", (text) => text.replace("base_url: http://127.0.0.1:8787/w/hermes/v1", "base_url: http://example.invalid/mine")],
    ["a duplicate owned key", (text) => text.replace("  base_url: http", "  base_url: http://127.0.0.1:8787/w/hermes/v1\n  base_url: http")],
    ["the plugin entry removed", (text) => text.replace("  - caveman_native\n", "")],
    ["the MCP command changed", (text) => text.replace(/^    command: (?!keep-mcp).*$/m, "    command: somebody-elses-mcp")],
  ]) {
    const { fx, configPath, env } = hermesFixture();
    assert.equal((await run(["enable", "hermes"], env)).code, 0);
    const command = journalledMcpCommand(fx.home);
    const mutated = mutate(HERMES_ROUND_TRIPPED(command));
    writeFileSync(configPath, mutated);

    const disabled = await run(["disable", "hermes"], env);
    assert.notEqual(disabled.code, 0, `${label}: disable must refuse\n${disabled.stdout}${disabled.stderr}`);
    // Refusing is only safe if it is also atomic: the user's file and the
    // journal that can still undo the install both have to survive it.
    assert.equal(readFileSync(configPath, "utf8"), mutated, `${label}: config must be untouched`);
    assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "hermes.json")), true, `${label}: journal must survive`);
  }
});

test("hermes value-restore keeps a CRLF config's line endings", async () => {
  // The literal path edits the raw string, so it never touched line endings.
  // The value path rebuilds the document from yamlLines/yamlText, which join
  // with \n — it must not convert a Windows user's file to LF behind them.
  const { fx, configPath, env } = hermesFixture();
  assert.equal((await run(["enable", "hermes"], env)).code, 0);
  const command = journalledMcpCommand(fx.home);
  writeFileSync(configPath, HERMES_ROUND_TRIPPED(command).replace(/\n/g, "\r\n"));

  const disabled = await run(["disable", "hermes"], env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const restored = readFileSync(configPath, "utf8");
  assert.match(restored, /^  provider: openai\r$/m);
  assert.doesNotMatch(restored, /(?<!\r)\n/, `every line must still end CRLF:\n${JSON.stringify(restored)}`);
});

test("hermes ownership reads the escaped and folded scalars a normaliser emits", async () => {
  // Two shapes PyYAML produces past its 80-column width, both verified against
  // the real emitter: a double-quoted scalar carrying `\xNN` escapes and a
  // `\`-at-end-of-line join, and a plain scalar folded onto a more-indented
  // continuation line (one space per break).
  const { fx, configPath, env } = hermesFixture();
  assert.equal((await run(["enable", "hermes"], env)).code, 0);
  const command = journalledMcpCommand(fx.home);
  const cut = command.lastIndexOf("/") + 1;
  const [head, tail] = [command.slice(0, cut), command.slice(cut)];
  // "…/\<newline>      \x63aveman-mcp" decodes to the same absolute path.
  const escaped = `"${head}\\\n      \\x${tail.charCodeAt(0).toString(16).padStart(2, "0")}${tail.slice(1)}"`;

  writeFileSync(configPath, HERMES_ROUND_TRIPPED(escaped));
  let doctor = JSON.parse((await run(["doctor", "hermes"], env)).stdout);
  assert.equal(doctor.components.mcp_recovery, true, "escaped + folded double-quoted scalar must read as ours");

  // A plain scalar folded across lines: the break folds to exactly one space.
  const plainFolded = `${head}folded\n      name/${tail}`;
  writeFileSync(configPath, HERMES_ROUND_TRIPPED(plainFolded));
  doctor = JSON.parse((await run(["doctor", "hermes"], env)).stdout);
  assert.equal(doctor.components.mcp_recovery, false, "a folded plain scalar must read as its folded VALUE, not ours");

  // Same document, but now the journal really does name that folded path — the
  // binary lives in a directory with a space, which is why a normaliser folds
  // the scalar there at all.
  const { fx: fx2, configPath: path2, env: base2 } = hermesFixture();
  const spacedBin = join(fx2.home, "mcp tools", "caveman-mcp");
  mkdirSync(dirname(spacedBin), { recursive: true });
  writeFileSync(spacedBin, readFileSync(join(fx2.home, "bin", "caveman-mcp")), { mode: 0o755 });
  chmodSync(spacedBin, 0o755);
  const env2 = { ...base2, CAVEMAN_MCP_BIN: spacedBin };
  const enabled2 = await run(["enable", "hermes"], env2);
  assert.equal(enabled2.code, 0, enabled2.stderr);
  assert.equal(journalledMcpCommand(fx2.home), spacedBin);
  const cut2 = spacedBin.indexOf("mcp tools");
  writeFileSync(path2, HERMES_ROUND_TRIPPED(`${spacedBin.slice(0, cut2)}mcp\n      tools/caveman-mcp`));
  doctor = JSON.parse((await run(["doctor", "hermes"], env2)).stdout);
  assert.equal(doctor.components.mcp_recovery, true, "a folded plain scalar must read as ours when it IS ours");
});

// A double-quoted scalar may fold onto a continuation line that begins with
// `#`. `yamlChildSpan` skipped every comment-looking line when it decided where
// the owned block ENDED, so such a continuation fell outside the span: disable
// spliced the block out, left the orphaned fragment behind, and still exited 0.
// The result is a config that no longer parses, reported as a clean uninstall.
test("hermes disable removes an owned MCP block whose command folds onto a #-leading line", async () => {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  mkdirSync(hermesHome, { recursive: true });
  const configPath = join(hermesHome, "config.yaml");
  writeFileSync(configPath, HERMES_USER_CONFIG);
  // A `#` in the binary path is what lets a fold land immediately before one.
  const hashBin = join(fx.home, "mcp#tools", "caveman-mcp");
  mkdirSync(dirname(hashBin), { recursive: true });
  writeFileSync(hashBin, readFileSync(join(fx.home, "bin", "caveman-mcp")), { mode: 0o755 });
  chmodSync(hashBin, 0o755);
  const env = { ...fx.env, HERMES_HOME: hermesHome, CAVEMAN_MCP_BIN: hashBin };
  assert.equal((await run(["enable", "hermes"], env)).code, 0);
  assert.equal(journalledMcpCommand(fx.home), hashBin);

  const cut = hashBin.indexOf("#");
  const doc = [
    "model:",
    "  default: gpt-5.5",
    "  provider: custom",
    "  base_url: http://127.0.0.1:8787/w/hermes/v1",
    "platforms:",
    "  telegram:",
    "    enabled: false",
    "plugins:",
    "  enabled:",
    "  - caveman_native",
    "  - herdr-agent-state",
    "mcp_servers:",
    "  caveman-native:",
    "    enabled: true",
    // `\` at end of line joins with no space, so this is the same command.
    `    command: "${hashBin.slice(0, cut)}\\`,
    `      ${hashBin.slice(cut)}"`,
    "  keep:",
    "    command: keep-mcp",
    "    enabled: true",
    "# a comment of the user's own, after the block",
    "_config_version: 52",
    "",
  ].join("\n");
  writeFileSync(configPath, doc);

  // The value reader already spans the fold, so the install reads as ours.
  const doctor = JSON.parse((await run(["doctor", "hermes"], env)).stdout);
  assert.equal(doctor.components.mcp_recovery, true);

  const disabled = await run(["disable", "hermes"], env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const restored = readFileSync(configPath, "utf8");
  // Nothing of the folded scalar may survive the removal.
  assert.doesNotMatch(restored, /caveman-mcp/, `orphaned fold left behind:\n${restored}`);
  assert.doesNotMatch(restored, /#tools/, `orphaned fold left behind:\n${restored}`);
  // mcp_servers must go straight from its key to the user's own entry.
  assert.match(restored, /^mcp_servers:\n {2}keep:$/m, `block removal corrupted the section:\n${restored}`);
  // Everything the user owns is still there, the trailing comment included.
  assert.match(restored, /^    command: keep-mcp$/m);
  assert.match(restored, /^  provider: openai$/m);
  assert.match(restored, /^  - herdr-agent-state$/m);
  assert.match(restored, /^# a comment of the user's own, after the block$/m);
  assert.match(restored, /^_config_version: 52$/m);
});

// Found reproducing #1492, and the reason that issue's own baseline could not
// be asserted: `caveman enable hermes` SUCCEEDS and the install then reads
// `degraded` straight away, with Core, lifecycle and recovery all inactive —
// for any config whose plugins.enabled list puts its items at two spaces.
//
// hermesPluginListContains scans for the next sibling mapping key BEFORE it
// skips comments, and `/^  [^ ].*?:/` matches a two-space comment whose text
// contains a colon. Caveman writes exactly one of those: the item-indent-padded
// `# >>> caveman:native-hermes-plugin` marker. So our own marker ended the item
// scan one line short of our own entry, hermesPluginOwned read false, and
// ownedHealthy collapsed every component with it.
//
// Two spaces is not an exotic layout: it is what `yaml.safe_dump` emits and
// what this suite's own round-trip fixture carries. Four spaces hid the bug
// because the comment skip is reached first when the marker is deeper.
test("hermes install reads healthy when plugins.enabled items sit at two spaces", async () => {
  for (const [label, items] of [
    ["two-space items", ["  - herdr-agent-state"]],
    ["four-space items", ["    - herdr-agent-state"]],
  ]) {
    const fx = fixture();
    const hermesHome = join(fx.home, ".hermes");
    mkdirSync(hermesHome, { recursive: true });
    const configPath = join(hermesHome, "config.yaml");
    writeFileSync(configPath, [
      "model:",
      "  default: gpt-5.5",
      "  provider: openai",
      "  base_url: https://api.openai.com/v1",
      "plugins:",
      "  enabled:",
      ...items,
      "mcp_servers:",
      "  keep:",
      "    command: keep-mcp",
      "    enabled: true",
      "",
    ].join("\n"));
    const env = { ...fx.env, HERMES_HOME: hermesHome };
    assert.equal((await run(["enable", "hermes"], env)).code, 0, label);

    const doctor = JSON.parse((await run(["doctor", "hermes"], env)).stdout);
    assert.equal(doctor.state, "installed",
      `${label}: a fresh install must not read degraded:\n${readFileSync(configPath, "utf8")}`);
    assert.equal(doctor.components.lifecycle_hooks, true, `${label}: ${JSON.stringify(doctor.components)}`);
    assert.equal(doctor.components.mcp_recovery, true, `${label}: ${JSON.stringify(doctor.components)}`);
    assert.equal(doctor.core_active, true, `${label}: Core must be active`);

    // And the install is still fully reversible.
    assert.equal((await run(["disable", "hermes"], env)).code, 0, label);
    const restored = readFileSync(configPath, "utf8");
    assert.doesNotMatch(restored, /caveman_native|caveman-native/, label);
    assert.match(restored, /^  provider: openai$/m, label);
    assert.match(restored, /- herdr-agent-state$/m, label);
  }
});

// Same reader, fail-open direction: a comment between `disabled:` and its items
// ended the scan, so an explicit deny read as "not listed" and enable installed
// over it — the #1489 class, reached through a comment rather than an escape.
test("hermes enable refuses a deny entry behind a comment line", async () => {
  for (const list of [
    ["plugins:", "  disabled:", "  # off for now: see notes", "  - caveman_native"],
    ["plugins:", "  enabled: []", "  disabled:", "  # off for now: see notes", "  - caveman_native"],
  ]) {
    const fx = fixture();
    const hermesHome = join(fx.home, ".hermes");
    mkdirSync(hermesHome, { recursive: true });
    const configPath = join(hermesHome, "config.yaml");
    const config = [
      "model:",
      "  default: gpt-5.5",
      "  provider: openai",
      "  base_url: https://api.openai.com/v1",
      ...list,
      "",
    ].join("\n");
    writeFileSync(configPath, config);
    const env = { ...fx.env, HERMES_HOME: hermesHome };

    const enabled = await run(["enable", "hermes"], env);
    assert.notEqual(enabled.code, 0, `an explicit deny must stop the install:\n${enabled.stdout}${enabled.stderr}`);
    assert.match(enabled.stderr + enabled.stdout, /disabled|unsupported/i);
    assert.equal(readFileSync(configPath, "utf8"), config, "the refusal must not rewrite the config");
    assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "hermes.json")), false);
  }
});

// #1487: ownership proves OUR value is still there; it must not also claim
// nothing of the user's has been ADDED. hermesMcpOwned compares `command` and
// `enabled` only, so a user who adds `cwd` to the normalised caveman-native
// entry still reads as unmodified — and the by-value restore then splices out
// the whole server span, that field with it. Hermes launches stdio servers with
// cwd, so this is a semantic edit, not formatting: disable must refuse, the way
// it already refuses a CHANGED command.
test("hermes disable refuses an MCP entry the user has added a field to", async () => {
  const { fx, configPath, env } = hermesFixture();
  assert.equal((await run(["enable", "hermes"], env)).code, 0);
  const command = journalledMcpCommand(fx.home);

  const edited = HERMES_ROUND_TRIPPED(command)
    .replace("    enabled: true\n  keep:", `    enabled: true\n    cwd: ${join(fx.home, "custom-workdir")}\n  keep:`);
  assert.match(edited, /^    cwd: /m, "the probe must actually add a field");
  writeFileSync(configPath, edited);

  const disabled = await run(["disable", "hermes"], env);
  assert.notEqual(disabled.code, 0, `an added MCP field must refuse destructive disable\n${disabled.stdout}${disabled.stderr}`);
  // Refusing is only safe if it is atomic: the user's field and the journal
  // that can still undo the install both survive.
  assert.equal(readFileSync(configPath, "utf8"), edited, "config must be untouched");
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "hermes.json")), true, "journal must survive");
});

// #1490: `mcp_block: null` is the NON-OWNERSHIP sentinel — the user's own
// caveman-native entry was already there, so disable never has to prove or
// remove it. hermesMcpOwned returns true for it, which is right for disable and
// wrong for everything that asks whether the server is still REGISTERED: delete
// the entry and status keeps claiming recovery against a server Hermes has no
// configuration to launch.
test("hermes status stops claiming MCP recovery once a pre-existing entry is removed", async () => {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  mkdirSync(hermesHome, { recursive: true });
  const configPath = join(hermesHome, "config.yaml");
  const preexisting = [
    "model:",
    "  default: gpt-5.5",
    "  provider: openai",
    "  base_url: https://api.openai.com/v1",
    "mcp_servers:",
    "  caveman-native:",
    "    command: their-own-caveman-mcp",
    "    enabled: true",
    "_config_version: 52",
    "",
  ].join("\n");
  writeFileSync(configPath, preexisting);
  const env = { ...fx.env, HERMES_HOME: hermesHome };
  assert.equal((await run(["enable", "hermes"], env)).code, 0);
  const journal = JSON.parse(readFileSync(join(fx.home, ".caveman", "integrations", "hermes.json"), "utf8"));
  const config = journal.operations.find((operation) => operation.kind === "hermes-config");
  assert.equal(config.owned.mcp_block, null, "the fixture must reach the non-ownership sentinel");

  // Healthy to start with: the entry is there, whoever wrote it.
  const before = JSON.parse((await run(["doctor", "hermes"], env)).stdout);
  assert.equal(before.components.mcp_recovery, true, JSON.stringify(before.components));

  // The user removes their own entry. Hermes now has no caveman-native server.
  writeFileSync(configPath, readFileSync(configPath, "utf8")
    .replace("  caveman-native:\n    command: their-own-caveman-mcp\n    enabled: true\n", ""));
  assert.doesNotMatch(readFileSync(configPath, "utf8"), /caveman-native/, "the probe must remove the entry");

  const after = JSON.parse((await run(["doctor", "hermes"], env)).stdout);
  assert.equal(after.components.mcp_recovery, false,
    `recovery must not be claimed with no server configured: ${JSON.stringify(after.components)}`);
});

// #1492: ownership and loadability are two questions (see the round-trip test
// above, which pins that a user-added deny entry must NOT break disable). The
// health side has the opposite obligation, and the comment over lifecycle_hooks
// already states it — "a plugin the host cannot load runs no hooks" — while the
// expression carries no membership term at all. Hermes applies `disabled` first
// and refuses to load the plugin, so its hooks cannot run.
test("hermes lifecycle hooks read inactive for a plugin the config disables", async () => {
  const { fx, configPath, env } = hermesFixture();
  assert.equal((await run(["enable", "hermes"], env)).code, 0);

  const healthy = JSON.parse((await run(["doctor", "hermes"], env)).stdout);
  assert.equal(healthy.components.lifecycle_hooks, true, JSON.stringify(healthy.components));

  // The user switches the plugin off the Hermes way, leaving our enabled entry
  // (and so our ownership, and so a working disable) exactly where it is.
  const installed = readFileSync(configPath, "utf8");
  const edited = installed.replace(/^plugins:$/m, "plugins:\n  disabled:\n    - caveman_native");
  assert.notEqual(edited, installed, "the probe must add a disabled list");
  writeFileSync(configPath, edited);

  const status = JSON.parse((await run(["doctor", "hermes"], env)).stdout);
  assert.equal(status.components.lifecycle_hooks, false,
    `a plugin Hermes refuses to load runs no hooks: ${JSON.stringify(status.components)}`);
  // Ownership is untouched: disable must still be able to undo the install.
  const disabled = await run(["disable", "hermes"], env);
  assert.equal(disabled.code, 0, disabled.stderr);
});

// #1488, literal path. Enable created `plugins:` itself, so its journalled
// block carries the parent key. Removing that block byte-for-byte takes the
// parent with it — and a list the user added under it afterwards is left
// dangling at two spaces under whatever section now precedes it. Here it lands
// under `platforms:`, which is valid YAML saying something the user never
// wrote: disable silently moved their plugin deny-list into another section.
test("hermes disable keeps a foreign sibling the user added under a parent we created", async () => {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  mkdirSync(hermesHome, { recursive: true });
  const configPath = join(hermesHome, "config.yaml");
  // No plugins:, no mcp_servers: — enable creates both parents.
  writeFileSync(configPath, [
    "model:",
    "  default: gpt-5.5",
    "  provider: openai",
    "  base_url: https://api.openai.com/v1",
    "platforms:",
    "  telegram:",
    "    enabled: false",
    "_config_version: 52",
    "",
  ].join("\n"));
  const env = { ...fx.env, HERMES_HOME: hermesHome };
  assert.equal((await run(["enable", "hermes"], env)).code, 0);

  // The user adds their own deny-list under the plugins: we created, after our
  // end marker, so every byte of our journalled block is still intact.
  const installed = readFileSync(configPath, "utf8");
  const endMarker = /^(.*caveman:native-hermes:plugin.*<<<.*|.*<<<.*caveman:native-hermes:plugin.*)$/m.exec(installed)
    ?? /^.*<<<.*plugin.*$/m.exec(installed);
  assert.ok(endMarker, `could not find the plugin end marker:\n${installed}`);
  const edited = installed.replace(endMarker[0], `${endMarker[0]}\n  disabled:\n    - foreign_plugin`);
  writeFileSync(configPath, edited);

  const disabled = await run(["disable", "hermes"], env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const restored = readFileSync(configPath, "utf8");
  assert.match(restored, /^  disabled:\n    - foreign_plugin$/m,
    `the user's own list must survive:\n${restored}`);
  // ... and must still be a child of plugins:, not of whatever section the
  // removal left above it.
  // `[ \t]*` rather than `\s*`, and `#[^\n]*` rather than `#.*`: with `\s*`
  // able to eat the newline the group itself then requires, a run of N blank
  // lines has 2^(N-1) partitions and the engine tries them all before failing.
  // Measured on the previous form with a near-matching tail: 74ms at 22 blank
  // lines, 1.2s at 26, 18s at 30 (CodeQL alert 119). Neither class can match a
  // newline now, so each repetition consumes exactly one line and the match is
  // linear. Semantics are unchanged — verified against this assertion's accept
  // cases (direct child, blank and comment lines between, an indented comment)
  // and its reject cases (another key between, a reparented list, a deeper
  // nesting), which are what give it its teeth.
  assert.match(restored, /^plugins:\n(?:[ \t]*(?:#[^\n]*)?\n)*  disabled:\n    - foreign_plugin$/m,
    `the user's list lost its parent:\n${restored}`);
  assert.doesNotMatch(restored, /caveman_native|caveman-native/, `our entries must be gone:\n${restored}`);
  assert.match(restored, /^  provider: openai$/m, "routing must be restored");
});

// #1488, by-value path. Same defect, reached through the reserialised-document
// branch: hermesRestoreOwnedByValue drops the `enabled:` row and the `plugins:`
// row whenever enable created them, without asking whether anything is still
// under them. A second plugin the user enabled afterwards is enough.
test("hermes value-restore keeps a second enabled plugin under a parent we created", async () => {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  mkdirSync(hermesHome, { recursive: true });
  const configPath = join(hermesHome, "config.yaml");
  writeFileSync(configPath, [
    "model:",
    "  default: gpt-5.5",
    "  provider: openai",
    "  base_url: https://api.openai.com/v1",
    "_config_version: 52",
    "",
  ].join("\n"));
  const env = { ...fx.env, HERMES_HOME: hermesHome };
  assert.equal((await run(["enable", "hermes"], env)).code, 0);
  const command = journalledMcpCommand(fx.home);

  // Markers gone (the #1410 round-trip), and the user has enabled one of their
  // own plugins beside ours.
  writeFileSync(configPath, [
    "model:",
    "  default: gpt-5.5",
    "  provider: custom",
    "  base_url: http://127.0.0.1:8787/w/hermes/v1",
    "_config_version: 52",
    "plugins:",
    "  enabled:",
    "  - caveman_native",
    "  - herdr-agent-state",
    "mcp_servers:",
    "  caveman-native:",
    `    command: ${command}`,
    "    enabled: true",
    "",
  ].join("\n"));

  const disabled = await run(["disable", "hermes"], env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const restored = readFileSync(configPath, "utf8");
  assert.match(restored, /^plugins:\n  enabled:\n  - herdr-agent-state$/m,
    `the user's own plugin lost its parent keys:\n${restored}`);
  assert.doesNotMatch(restored, /caveman_native|caveman-native/, `our entries must be gone:\n${restored}`);
  assert.match(restored, /^  provider: openai$/m, "routing must be restored");
});

test("Hermes lifecycle bridge returns stable Core without persisting raw prompt", async () => {
  const fx = fixture();
  const secretPrompt = "fix auth with sk-secret-never-store";
  const out = await run(
    ["native-hook", "hermes", "UserPromptSubmit"],
    fx.env,
    JSON.stringify({ event_name: "UserPromptSubmit", session_id: "s1", prompt: { bytes: secretPrompt.length, sha256: "sha256:abc" } }),
  );
  assert.equal(out.code, 0, out.stderr);
  const response = JSON.parse(out.stdout);
  assert.match(response.context, /Build simplest complete system/);
  assert.match(response.context, /Coherent wider change beats cramped patch/);
  const events = readFileSync(join(fx.home, ".caveman", "runtime", "native-events.jsonl"), "utf8");
  assert.match(events, /"agent":"hermes"/);
  assert.doesNotMatch(events, /sk-secret-never-store/);

  // SessionStart returns stable Core, and initialized UserPromptSubmit skips
  // re-emitting Core so turn 2+ keeps turn 1's cached prefix intact.
  const started = await run(
    ["native-hook", "hermes", "SessionStart"],
    fx.env,
    JSON.stringify({ event_name: "SessionStart", session_id: "s2" }),
  );
  assert.equal(started.code, 0, started.stderr);
  const startResp = JSON.parse(started.stdout);
  assert.match(startResp.context, /Build simplest complete system/);
  const turn2 = await run(
    ["native-hook", "hermes", "UserPromptSubmit"],
    fx.env,
    JSON.stringify({ event_name: "UserPromptSubmit", session_id: "s2", session_initialized: true, prompt: { bytes: 12, sha256: "sha256:def" } }),
  );
  assert.equal(turn2.code, 0, turn2.stderr);
  assert.equal(turn2.stdout.trim(), "", "initialized follow-up prompt without dynamic runtime hint must not re-inject Core");
});

test("Hermes plugin injects Core + signed marker once on turn 1, preserves cache on turn 2+, and correlates tool session_id", async () => {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  mkdirSync(hermesHome, { recursive: true });
  writeFileSync(join(hermesHome, "config.yaml"), "model:\n  default: gpt-5.5\n  provider: openai\n  base_url: https://api.openai.com/v1\n");
  const env = { ...fx.env, HERMES_HOME: hermesHome };
  assert.equal((await run(["enable", "hermes"], env)).code, 0);

  const pluginFile = join(hermesHome, "plugins", "caveman_native", "__init__.py");
  const pluginSrc = readFileSync(pluginFile, "utf8");
  assert.match(pluginSrc, /"SessionStart": 10/, "SessionStart must allow cold proxy revival");
  assert.match(pluginSrc, /"UserPromptSubmit": 8/, "UserPromptSubmit must allow mid-session revival");

  // Replace stub caveman with a script that mimics real SessionStart (Core + marker)
  // and UserPromptSubmit (dynamic hint only when session_initialized is true).
  const logFile = join(fx.home, "hermes-calls.jsonl");
  writeFileSync(join(fx.home, "bin", "caveman"), `#!/usr/bin/env node
const fs = require("node:fs");
const event = process.argv[4];
const payload = JSON.parse(fs.readFileSync(0, "utf8") || "{}");
fs.appendFileSync(${JSON.stringify(logFile)}, JSON.stringify({ event, payload }) + "\\n");
if (event === "SessionStart") {
  process.stdout.write(JSON.stringify({ context: "STABLE_CORE\\n[[caveman-session-v1 sid=\\"aGVybWVzOnMx\\" sig=\\"" + "a".repeat(64) + "\\"]]" }));
} else if (event === "UserPromptSubmit") {
  if (!payload.session_initialized) {
    process.stdout.write(JSON.stringify({ context: "FALLBACK_CORE" }));
  } else if (payload.task_type === "bugfix") {
    process.stdout.write(JSON.stringify({ context: "DYNAMIC_BUGFIX_HINT" }));
  }
}
`, { mode: 0o755 });

  const pyScript = `
import importlib.util, json, sys
spec = importlib.util.spec_from_file_location("caveman_native", ${JSON.stringify(pluginFile)})
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)
hooks = {}
class Ctx:
    def register_hook(self, name, fn):
        hooks[name] = fn
mod.register(Ctx())
hooks["on_session_start"](session_id="s1", model="gpt-5.5", platform="cli")
t1 = hooks["pre_llm_call"](session_id="s1", user_message="fix cache bug", model="gpt-5.5", platform="cli")
t2 = hooks["pre_llm_call"](session_id="s1", user_message="explain result", model="gpt-5.5", platform="cli")
t3 = hooks["pre_llm_call"](session_id="s1", user_message="fix another error", model="gpt-5.5", platform="cli")
hooks["pre_tool_call"](tool_name="bash", args={"cmd": "ls"}, task_id="task-9", session_id="s1")
hooks["post_tool_call"](tool_name="bash", args={"cmd": "ls"}, result="ok", task_id="task-9", duration_ms=5, session_id="s1")
hooks["pre_verify"](task_id="task-9", session_id="s1")
hooks["on_session_end"](session_id="s1")
print(json.dumps({"t1": t1, "t2": t2, "t3": t3}))
`;
  const py = spawnSync("python3", ["-c", pyScript], { env, encoding: "utf8" });
  assert.equal(py.status, 0, py.stderr);
  const res = JSON.parse(py.stdout);
  assert.match(res.t1.context, /^STABLE_CORE\n\[\[caveman-session-v1 /, "turn 1 delivers Core + signed marker");
  assert.match(res.t1.context, /DYNAMIC_BUGFIX_HINT/, "turn 1 keeps dynamic prompt guidance");
  assert.equal(res.t2, null, "turn 2 without dynamic guidance injects nothing — Core is never repeated");
  assert.equal(res.t3.context, "DYNAMIC_BUGFIX_HINT", "turn 3 delivers only dynamic guidance without repeating Core");

  const calls = readFileSync(logFile, "utf8").trim().split("\n").map((line) => JSON.parse(line));
  assert.deepEqual(calls.map((c) => c.event), ["SessionStart", "UserPromptSubmit", "UserPromptSubmit", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop", "SessionEnd"]);
  assert.equal(calls[1].payload.session_initialized, true);
  assert.equal(calls[4].payload.session_id, "s1", "PreToolUse prefers session_id over task_id");
  assert.equal(calls[5].payload.session_id, "s1", "PostToolUse prefers session_id over task_id");
  assert.equal(calls[6].payload.session_id, "s1", "Stop prefers session_id over task_id");
});

test("enable/disable gemini installs lifecycle, MCP, routing and preserves later user edits", async () => {
  const fx = fixture();
  const geminiDir = join(fx.home, ".gemini");
  mkdirSync(geminiDir, { recursive: true });
  const settingsPath = join(geminiDir, "settings.json");
  const envPath = join(geminiDir, ".env");
  writeFileSync(settingsPath, JSON.stringify({
    theme: "keep",
    hooks: { SessionStart: [{ hooks: [{ type: "command", command: "keep-start" }] }] },
    mcpServers: { other: { command: "other-mcp" } },
  }, null, 2) + "\n");
  writeFileSync(envPath, "GEMINI_API_KEY=keep\n");

  const enabled = await run(["enable", "gemini"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const settings = JSON.parse(readFileSync(settingsPath, "utf8"));
  assert.equal(settings.theme, "keep");
  assert.equal(settings.mcpServers.other.command, "other-mcp");
  assert.match(settings.mcpServers.caveman.command, /caveman-mcp/);
  for (const event of ["SessionStart", "BeforeAgent", "BeforeModel", "BeforeTool", "AfterTool", "AfterModel", "PreCompress", "AfterAgent", "SessionEnd"]) {
    assert.match(JSON.stringify(settings.hooks[event]), /native-hook gemini/, event);
  }
  assert.match(JSON.stringify(settings.hooks.BeforeTool), /shrink-hook/);
  const installedEnv = readFileSync(envPath, "utf8");
  assert.match(installedEnv, /GOOGLE_GEMINI_BASE_URL=http:\/\/127\.0\.0\.1:8787\/w\/gemini/);
  assert.match(installedEnv, /GOOGLE_VERTEX_BASE_URL=http:\/\/127\.0\.0\.1:8787\/w\/gemini\/vertex/);
  assert.ok(existsSync(join(fx.home, ".caveman", "integrations", "gemini.json")));

  settings.later = true;
  settings.hooks.SessionStart.push({ hooks: [{ type: "command", command: "later-user-hook" }] });
  writeFileSync(settingsPath, JSON.stringify(settings, null, 2) + "\n");
  writeFileSync(envPath, `${installedEnv}LATER_USER_VALUE=yes\n`);
  const disabled = await run(["disable", "gemini"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const restored = JSON.parse(readFileSync(settingsPath, "utf8"));
  assert.equal(restored.theme, "keep");
  assert.equal(restored.later, true);
  assert.equal(restored.mcpServers.other.command, "other-mcp");
  assert.equal(restored.mcpServers.caveman, undefined);
  assert.match(JSON.stringify(restored), /later-user-hook/);
  assert.doesNotMatch(JSON.stringify(restored), /native-hook gemini|shrink-hook/);
  const restoredEnv = readFileSync(envPath, "utf8");
  assert.match(restoredEnv, /GEMINI_API_KEY=keep/);
  assert.match(restoredEnv, /LATER_USER_VALUE=yes/);
  assert.doesNotMatch(restoredEnv, /caveman:native-routing|GEMINI_BASE_URL/);
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "gemini.json")), false);
});

// With GOOGLE_GEMINI_BASE_URL set, Gemini CLI resolves an unset auth type to
// `gateway`, which its own headless validator rejects (exit 41). Enable pins the
// API-key type only where the user has made no choice of their own.
test("enable gemini selects API-key auth only when unset, and disable withdraws only its own value", async () => {
  const geminiFixture = (settings, extraEnv = {}) => {
    const fx = fixture();
    const settingsPath = join(fx.home, ".gemini", "settings.json");
    mkdirSync(dirname(settingsPath), { recursive: true });
    if (settings) writeFileSync(settingsPath, JSON.stringify(settings, null, 2) + "\n");
    const env = { ...fx.env, ...extraEnv };
    for (const key of ["GOOGLE_GENAI_USE_GCA", "GOOGLE_GENAI_USE_VERTEXAI", "CLOUD_SHELL", "GEMINI_CLI_USE_COMPUTE_ADC"]) if (!(key in extraEnv)) delete env[key];
    return { env, settingsPath, read: () => JSON.parse(readFileSync(settingsPath, "utf8")) };
  };

  const unset = geminiFixture({ theme: "keep" });
  const enabled = await run(["enable", "gemini"], unset.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  assert.match(enabled.stderr, /security\.auth\.selectedType = gemini-api-key/);
  assert.equal(unset.read().security.auth.selectedType, "gemini-api-key");
  writeFileSync(unset.settingsPath, JSON.stringify({ ...unset.read(), later: true }, null, 2) + "\n");
  // A re-wire to a moved gateway restores, then pins again: never doubled, never leaked.
  const moved = { ...unset.env, CAVE_GATEWAY_URL: await unusedGateway() };
  assert.equal((await run(["enable", "gemini"], moved)).code, 0);
  assert.equal(unset.read().security.auth.selectedType, "gemini-api-key");
  assert.equal((await run(["disable", "gemini"], moved)).code, 0);
  assert.equal(unset.read().security, undefined);
  assert.equal(unset.read().later, true);

  // An install from before the pin journals no selected_auth; enable re-wires it.
  const legacy = geminiFixture({ theme: "keep" });
  assert.equal((await run(["enable", "gemini"], legacy.env)).code, 0);
  const journalPath = join(dirname(dirname(legacy.settingsPath)), ".caveman", "integrations", "gemini.json");
  const journal = JSON.parse(readFileSync(journalPath, "utf8"));
  delete journal.operations.find((item) => item.kind === "gemini-settings").owned.selected_auth;
  writeFileSync(journalPath, JSON.stringify(journal, null, 2));
  const { security: _pinned, ...withoutPin } = legacy.read();
  writeFileSync(legacy.settingsPath, JSON.stringify(withoutPin, null, 2) + "\n");
  const upgraded = await run(["enable", "gemini"], legacy.env);
  assert.equal(upgraded.code, 0, upgraded.stderr);
  assert.match(upgraded.stderr, /wiring refreshed[\s\S]*selectedType = gemini-api-key/);
  assert.equal(legacy.read().security.auth.selectedType, "gemini-api-key");
  assert.match((await run(["enable", "gemini"], legacy.env)).stderr, /already enabled/);
  assert.equal((await run(["disable", "gemini"], legacy.env)).code, 0);
  assert.equal(legacy.read().security, undefined);

  // Containers the user already had survive an edited-file disable.
  const empty = geminiFixture({ security: { auth: {} } });
  assert.equal((await run(["enable", "gemini"], empty.env)).code, 0);
  writeFileSync(empty.settingsPath, JSON.stringify({ ...empty.read(), later: true }, null, 2) + "\n");
  assert.equal((await run(["disable", "gemini"], empty.env)).code, 0);
  assert.deepEqual(empty.read().security, { auth: {} });

  const rechosen = geminiFixture(null);
  assert.equal((await run(["enable", "gemini"], rechosen.env)).code, 0);
  const afterEnable = rechosen.read();
  afterEnable.security.auth.selectedType = "oauth-personal";
  writeFileSync(rechosen.settingsPath, JSON.stringify(afterEnable, null, 2) + "\n");
  assert.equal((await run(["disable", "gemini"], rechosen.env)).code, 0);
  assert.equal(rechosen.read().security.auth.selectedType, "oauth-personal");

  const oauth = geminiFixture({ security: { auth: { selectedType: "oauth-personal" } } });
  assert.equal((await run(["enable", "gemini"], oauth.env)).code, 0);
  assert.equal(oauth.read().security.auth.selectedType, "oauth-personal");
  assert.equal((await run(["disable", "gemini"], oauth.env)).code, 0);
  assert.equal(oauth.read().security.auth.selectedType, "oauth-personal");

  // Gemini resolves the Vertex and GCA switches before the base URL, and writes
  // Cloud Shell's type itself, so a pinned type would override their choice.
  for (const key of ["GOOGLE_GENAI_USE_VERTEXAI", "CLOUD_SHELL"]) {
    const switched = geminiFixture({}, { [key]: "true" });
    assert.equal((await run(["enable", "gemini"], switched.env)).code, 0);
    assert.equal(switched.read().security, undefined, key);
  }
  const dotenvGca = geminiFixture({});
  // The last line wins, as in Gemini's dotenv.
  writeFileSync(join(dirname(dotenvGca.settingsPath), ".env"), "GOOGLE_GENAI_USE_GCA=false\nGOOGLE_GENAI_USE_GCA=true\n");
  assert.equal((await run(["enable", "gemini"], dotenvGca.env)).code, 0);
  assert.equal(dotenvGca.read().security, undefined);
});

test("enable/disable opencode installs one native plugin, routed providers and reversible MCP", async () => {
  const fx = fixture();
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  const configPath = join(configDir, "opencode.json");
  writeFileSync(configPath, JSON.stringify({
    theme: "keep",
    provider: {
      // An older Caveman route: re-pointed, and put back on disable. A
      // baseURL of the user's own is left as is (see below).
      openai: { options: { baseURL: "http://127.0.0.1:9999/w/opencode/openai/v1", keep: true } },
      custom: { options: { baseURL: "https://custom.example" } },
    },
    mcp: { other: { type: "local", command: ["other"] } },
  }, null, 2) + "\n");

  const enabled = await run(["enable", "opencode"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const installed = JSON.parse(readFileSync(configPath, "utf8"));
  assert.equal(installed.provider.openai.options.baseURL, "http://127.0.0.1:8787/w/opencode/openai/v1");
  assert.equal(installed.provider.openai.options.keep, true);
  assert.equal(installed.provider.anthropic.options.baseURL, "http://127.0.0.1:8787/w/opencode/anthropic/v1");
  // opencode-go serves OpenAI and Anthropic wire shapes from opencode.ai, so it
  // needs the proxy's opencode-go mount, not the openai/anthropic routes (#1090).
  assert.equal(installed.provider["opencode-go"].options.baseURL, "http://127.0.0.1:8787/w/opencode/compat/opencode-go/v1");
  assert.equal(installed.provider.custom.options.baseURL, "https://custom.example");
  assert.match(installed.mcp.caveman.command[0], /caveman-mcp/);
  const pluginPath = join(configDir, "plugins", "caveman-native.js");
  const plugin = readFileSync(pluginPath, "utf8");
  for (const surface of ["chat.message", "experimental.chat.system.transform", "tool.execute.before", "tool.execute.after", "experimental.session.compacting"]) {
    assert.match(plugin, new RegExp(surface.replaceAll(".", "\\.")));
  }
  assert.match(plugin, /native-hook", "opencode/);
  assertHidesChildWindows(plugin, "opencode native plugin");
  assert.match(plugin, /export const CavemanNative/, "an OpenCode 1.x host keeps the V1 hook map (#1083)");
  const syntax = spawnSync(process.execPath, ["--check", pluginPath], { encoding: "utf8" });
  assert.equal(syntax.status, 0, syntax.stderr);
  const pluginModule = await import(`${pathToFileURL(pluginPath).href}?test=${Date.now()}`);
  const hooks = await pluginModule.CavemanNative();
  const system = { system: [] };
  await hooks["experimental.chat.system.transform"]({ sessionID: "oc-1", model: {} }, system);
  assert.deepEqual(system.system, ["Caveman Core fixture"]);
  writeFileSync(fx.env.CAVE_NATIVE_CAPTURE, "");
  const previousCapture = process.env.CAVE_NATIVE_CAPTURE;
  process.env.CAVE_NATIVE_CAPTURE = fx.env.CAVE_NATIVE_CAPTURE;
  await hooks["chat.message"](
    { sessionID: "oc-1", model: { modelID: "m", providerID: "p" } },
    { parts: [{ type: "text", text: "Yes, add billing support" }] },
  );
  await hooks["chat.message"](
    { sessionID: "oc-1", model: { modelID: "m", providerID: "p" } },
    { parts: [{ type: "text", text: "fix that" }] },
  );
  const capturedPrompts = readFileSync(fx.env.CAVE_NATIVE_CAPTURE, "utf8").trim().split("\n").filter(Boolean)
    .map((line) => JSON.parse(Buffer.from(line, "base64").toString("utf8")));
  const taskProfiles = capturedPrompts.filter((item) => Object.hasOwn(item, "task_continuation"));
  assert.equal(taskProfiles.length, 2, JSON.stringify(capturedPrompts));
  assert.equal(taskProfiles[0].task_continuation, false);
  assert.equal(taskProfiles[1].task_continuation, true);
  if (previousCapture === undefined) delete process.env.CAVE_NATIVE_CAPTURE;
  else process.env.CAVE_NATIVE_CAPTURE = previousCapture;
  const before = { args: { command: "git status" } };
  await hooks["tool.execute.before"]({ tool: "bash", sessionID: "oc-1", callID: "c1" }, before);
  assert.equal(before.args.command, "caveman shrink -- git status");
  const after = { title: "", output: "large exact output", metadata: {} };
  await hooks["tool.execute.after"]({ tool: "bash", sessionID: "oc-1", callID: "c1", args: before.args }, after);
  assert.equal(after.output, "[CommandResult] full: ccr://fixture");
  await hooks.dispose();

  installed.later = "preserve";
  installed.provider.openai.options.later = 1;
  installed.mcp.later = { type: "local", command: ["later"] };
  writeFileSync(configPath, JSON.stringify(installed, null, 2) + "\n");
  const disabled = await run(["disable", "opencode"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const restored = JSON.parse(readFileSync(configPath, "utf8"));
  assert.equal(restored.theme, "keep");
  assert.equal(restored.later, "preserve");
  assert.equal(restored.provider.openai.options.baseURL, "http://127.0.0.1:9999/w/opencode/openai/v1");
  assert.equal(restored.provider.openai.options.later, 1);
  assert.equal(restored.provider.anthropic, undefined);
  assert.equal(restored.provider["opencode-go"], undefined);
  assert.equal(restored.provider.custom.options.baseURL, "https://custom.example");
  assert.equal(restored.mcp.other.command[0], "other");
  assert.equal(restored.mcp.later.command[0], "later");
  assert.equal(restored.mcp.caveman, undefined);
  assert.equal(existsSync(pluginPath), false);
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "opencode.json")), false);
});

test("status recognizes native OpenCode MCP recovery without a legacy marker", async () => {
  const fx = fixture();
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });

  const configPath = join(configDir, "opencode.json");
  writeFileSync(configPath, JSON.stringify({}) + "\n");

  const enabled = await run(["enable", "opencode"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);

  assert.equal(
    existsSync(join(fx.home, ".caveman", "mcp", "opencode.json")),
    false,
  );

  const installed = JSON.parse(readFileSync(configPath, "utf8"));
  assert.ok(installed.mcp?.caveman);

  const status = await run(["status"], fx.env);
  assert.equal(status.code, 0, status.stderr);
  assert.doesNotMatch(status.stdout + status.stderr, /MCP recovery missing/);
});

test("enable/status/disable opencode preserves and routes OpenCode 2.x V2 providers and mcp.servers", async () => {
  const fx = fixture({ opencodeVersion: "opencode v2.0.22" });
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  const configPath = join(configDir, "opencode.json");
  writeFileSync(configPath, JSON.stringify({
    $schema: "https://opencode.ai/config.json",
    providers: {
      openai: { settings: { baseURL: "http://127.0.0.1:9999/w/opencode/openai/v1", keep: true } },
      custom: { settings: { baseURL: "https://custom.example" } },
    },
    mcp: {
      servers: {
        shadcn: { type: "local", command: ["npx", "shadcn@latest", "mcp"], disabled: false },
      },
    },
  }, null, 2) + "\n");

  const enabled = await run(["enable", "opencode"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);

  const installed = JSON.parse(readFileSync(configPath, "utf8"));
  // OpenCode 2.x ignores V1 `provider` when V2 `providers` is present in the same file.
  assert.equal(installed.provider, undefined);
  assert.equal(installed.providers.openai.settings.baseURL, "http://127.0.0.1:8787/w/opencode/openai/v1");
  assert.equal(installed.providers.openai.settings.keep, true);
  assert.equal(installed.providers.anthropic.settings.baseURL, "http://127.0.0.1:8787/w/opencode/anthropic/v1");
  assert.equal(installed.providers["opencode-go"].settings.baseURL, "http://127.0.0.1:8787/w/opencode/compat/opencode-go/v1");
  assert.equal(installed.providers.custom.settings.baseURL, "https://custom.example");
  assert.equal(installed.mcp.caveman, undefined);
  assert.equal(installed.mcp.servers.shadcn.disabled, false);
  assert.equal(installed.mcp.servers.caveman.disabled, false);

  const status = await run(["status"], fx.env);
  assert.equal(status.code, 0, status.stderr);
  assert.doesNotMatch(status.stdout + status.stderr, /MCP recovery missing/);

  const doctor = await run(["doctor", "opencode"], fx.env);
  assert.equal(doctor.code, 0, doctor.stderr);
  const report = JSON.parse(doctor.stdout);
  assert.equal(report.state, "installed");
  assert.equal(report.components.mcp_recovery, true);

  installed.providers.openai.settings.later = 1;
  writeFileSync(configPath, JSON.stringify(installed, null, 2) + "\n");

  const disabled = await run(["disable", "opencode"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const restored = JSON.parse(readFileSync(configPath, "utf8"));
  assert.equal(restored.providers.openai.settings.baseURL, "http://127.0.0.1:9999/w/opencode/openai/v1");
  assert.equal(restored.providers.openai.settings.later, 1);
  assert.equal(restored.providers.anthropic, undefined);
  assert.equal(restored.providers["opencode-go"], undefined);
  assert.equal(restored.providers.custom.settings.baseURL, "https://custom.example");
  assert.equal(restored.mcp.servers.shadcn.disabled, false);
  assert.equal(restored.mcp.servers.caveman, undefined);
});

test("routedOpenCodeArgs injects --standalone for OpenCode 2.x interactive and run launches only", async () => {
  const { routedOpenCodeArgs } = await import("../dist/index.js");
  // OpenCode 1.x never receives --standalone.
  assert.deepEqual(routedOpenCodeArgs("opencode", ["run", "hi"], 1), ["run", "hi"]);
  assert.deepEqual(routedOpenCodeArgs("opencode", [], 1), []);
  // OpenCode 2.x adds --standalone for default TUI, run, and mini.
  assert.deepEqual(routedOpenCodeArgs("opencode", [], 2), ["--standalone"]);
  assert.deepEqual(routedOpenCodeArgs("opencode", ["."], 2), ["--standalone", "."]);
  assert.deepEqual(routedOpenCodeArgs("opencode", ["run", "-m", "openai/gpt-5.4", "hi"], 2), ["run", "--standalone", "-m", "openai/gpt-5.4", "hi"]);
  assert.deepEqual(routedOpenCodeArgs("opencode", ["mini", "-c"], 2), ["mini", "--standalone", "-c"]);
  // Respects explicit standalone/server/help/version and non-session subcommands.
  assert.deepEqual(routedOpenCodeArgs("opencode", ["run", "--standalone", "hi"], 2), ["run", "--standalone", "hi"]);
  assert.deepEqual(routedOpenCodeArgs("opencode", ["run", "--server", "http://127.0.0.1:4096", "hi"], 2), ["run", "--server", "http://127.0.0.1:4096", "hi"]);
  assert.deepEqual(routedOpenCodeArgs("opencode", ["--server=http://127.0.0.1:4096"], 2), ["--server=http://127.0.0.1:4096"]);
  assert.deepEqual(routedOpenCodeArgs("opencode", ["--help"], 2), ["--help"]);
  assert.deepEqual(routedOpenCodeArgs("opencode", ["service", "status"], 2), ["service", "status"]);
  assert.deepEqual(routedOpenCodeArgs("opencode", ["debug", "config"], 2), ["debug", "config"]);
});

test("status keeps native OpenCode MCP recovery when provider routing drifts", async () => {
  const fx = fixture();
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });

  const configPath = join(configDir, "opencode.json");
  writeFileSync(configPath, JSON.stringify({}) + "\n");

  const enabled = await run(["enable", "opencode"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);

  const installed = JSON.parse(readFileSync(configPath, "utf8"));
  installed.provider.openai.options.baseURL =
    "http://127.0.0.1:8787/chatgpt";
  writeFileSync(configPath, JSON.stringify(installed, null, 2) + "\n");

  const status = await run(["status"], fx.env);
  assert.equal(status.code, 0, status.stderr);

  const output = status.stdout + status.stderr;
  assert.doesNotMatch(output, /MCP recovery missing/);
});

test("doctor and status warn when OpenCode's active provider is not routed (#1190)", async () => {
  const fx = fixture();
  const env = { ...fx.env, XDG_DATA_HOME: join(fx.home, ".local", "share") };
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  const configPath = join(configDir, "opencode.json");
  writeFileSync(configPath, JSON.stringify({ model: "github-copilot/gpt-5" }) + "\n");
  assert.equal((await run(["enable", "opencode"], env)).code, 0);
  const warning = /OpenCode's active provider "github-copilot" is not routed through Caveman/;

  const doctor = JSON.parse((await run(["doctor", "opencode"], env)).stdout);
  assert.equal(doctor.state, "installed", "an unrouted provider is a warning, not a broken install");
  assert.match(doctor.warnings.join("\n"), warning);
  const status = await run(["status"], env);
  assert.equal(status.code, 0, status.stderr);
  assert.match(status.stdout, warning);

  // No model set: a Copilot-only sign-in is the active provider.
  const config = JSON.parse(readFileSync(configPath, "utf8"));
  delete config.model;
  writeFileSync(configPath, JSON.stringify(config, null, 2) + "\n");
  mkdirSync(join(fx.home, ".local", "share", "opencode"), { recursive: true });
  writeFileSync(join(fx.home, ".local", "share", "opencode", "auth.json"), JSON.stringify({ "github-copilot": { type: "oauth" } }));
  assert.match(JSON.parse((await run(["doctor", "opencode"], env)).stdout).warnings.join("\n"), warning);

  config.model = "openai/gpt-5";
  writeFileSync(configPath, JSON.stringify(config, null, 2) + "\n");
  assert.deepEqual(JSON.parse((await run(["doctor", "opencode"], env)).stdout).warnings, []);
  config.model = "opencode-go/glm-5.2";
  writeFileSync(configPath, JSON.stringify(config, null, 2) + "\n");
  assert.deepEqual(JSON.parse((await run(["doctor", "opencode"], env)).stdout).warnings, []);
});

// #1254: the routed set is read from the install journal, which holds only the
// three routes `enable` writes. A provider the user routed by hand — baseURL
// pointed at the gateway's own /w/opencode compat mount, with the matching
// mount in caveman.yaml — was therefore reported as going direct and
// "not compressed or counted", while the proxy's own request table showed
// every one of its calls. Same shape as #1212 on the pi extension: the check
// looked at the provider NAME and never at where it actually sends requests.
test("an OpenCode provider routed by hand through a compat mount is not called unrouted (#1254)", async () => {
  const fx = fixture();
  const env = { ...fx.env, XDG_DATA_HOME: join(fx.home, ".local", "share") };
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  const configPath = join(configDir, "opencode.json");
  writeFileSync(configPath, JSON.stringify({}) + "\n");
  assert.equal((await run(["enable", "opencode"], env)).code, 0);

  // The reporter's setup: one signed-in provider, no model pinned, baseURL on
  // the gateway's compat mount, and that mount declared in caveman.yaml.
  mkdirSync(join(fx.home, ".local", "share", "opencode"), { recursive: true });
  writeFileSync(join(fx.home, ".local", "share", "opencode", "auth.json"), JSON.stringify({ "ollama-cloud": { type: "api" } }));
  writeFileSync(join(fx.home, ".caveman", "caveman.yaml"), "compat:\n  ollama-cloud:\n    base_url: https://ollama.com/v1\n");

  const routedThroughMount = (baseURL) => {
    const config = JSON.parse(readFileSync(configPath, "utf8"));
    config.provider["ollama-cloud"] = { options: { baseURL } };
    delete config.model;
    writeFileSync(configPath, JSON.stringify(config, null, 2) + "\n");
  };

  routedThroughMount("http://127.0.0.1:8787/w/opencode/compat/ollama-cloud/v1");
  const doctor = JSON.parse((await run(["doctor", "opencode"], env)).stdout);
  assert.equal(doctor.state, "installed");
  assert.deepEqual(doctor.warnings, [], "a provider pointed at its own compat mount IS routed");

  // A pinned model reaches the other branch of the same check.
  const pinned = JSON.parse(readFileSync(configPath, "utf8"));
  pinned.model = "ollama-cloud/qwen3-coder:480b";
  writeFileSync(configPath, JSON.stringify(pinned, null, 2) + "\n");
  assert.deepEqual(JSON.parse((await run(["doctor", "opencode"], env)).stdout).warnings, []);

  // The built-in wedge paths enable itself writes are routed for the same
  // reason, whatever name the user filed them under.
  routedThroughMount("http://127.0.0.1:8787/w/opencode/openai/v1");
  assert.deepEqual(JSON.parse((await run(["doctor", "opencode"], env)).stdout).warnings, []);
});

test("OpenCode providers that really do go direct still warn (#1254 keeps #1190)", async () => {
  const fx = fixture();
  const env = { ...fx.env, XDG_DATA_HOME: join(fx.home, ".local", "share") };
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  const configPath = join(configDir, "opencode.json");
  writeFileSync(configPath, JSON.stringify({}) + "\n");
  assert.equal((await run(["enable", "opencode"], env)).code, 0);
  mkdirSync(join(fx.home, ".local", "share", "opencode"), { recursive: true });
  writeFileSync(join(fx.home, ".local", "share", "opencode", "auth.json"), JSON.stringify({ "ollama-cloud": { type: "api" } }));
  writeFileSync(join(fx.home, ".caveman", "caveman.yaml"), "compat:\n  ollama-cloud:\n    base_url: https://ollama.com/v1\n");

  const warnings = async (baseURL) => {
    const config = JSON.parse(readFileSync(configPath, "utf8"));
    delete config.model;
    if (baseURL === undefined) delete config.provider["ollama-cloud"];
    else config.provider["ollama-cloud"] = { options: { baseURL } };
    writeFileSync(configPath, JSON.stringify(config, null, 2) + "\n");
    return JSON.parse((await run(["doctor", "opencode"], env)).stdout).warnings.join("\n");
  };

  // No baseURL at all, and a baseURL aimed at the upstream: both go direct.
  assert.match(await warnings(undefined), /"ollama-cloud" is not routed through Caveman/);
  assert.match(await warnings("https://ollama.com/v1"), /"ollama-cloud" is not routed through Caveman/);
  // Another process on the gateway's port is not the gateway's wedge.
  assert.match(await warnings("http://127.0.0.1:8787/v1"), /"ollama-cloud" is not routed through Caveman/);

  // Pointed at a compat mount that does not exist, the request reaches the
  // proxy and 404s. Saying it "goes direct" names the wrong cause, so this
  // case gets the mount it is missing instead.
  const missingMount = await warnings("http://127.0.0.1:8787/w/opencode/compat/typo-cloud/v1");
  assert.match(missingMount, /compat\.typo-cloud\.base_url/);
  assert.doesNotMatch(missingMount, /goes? direct/);
});

test("status recognizes native OpenCode MCP recovery when the config rewrites key order", async () => {
  const fx = fixture();
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });

  const configPath = join(configDir, "opencode.json");
  writeFileSync(configPath, JSON.stringify({}) + "\n");

  const enabled = await run(["enable", "opencode"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);

  const installed = JSON.parse(readFileSync(configPath, "utf8"));
  const caveman = installed.mcp.caveman;
  const keys = Object.keys(caveman);
  assert.ok(keys.length > 1, "registration needs >1 key for a reorder to be meaningful");

  // Same registration, keys serialized in the opposite order. Any writer that
  // round-trips this file through a sorted or rebuilt map produces this, and the
  // registration is still byte-for-byte equivalent as a value.
  const reordered = {};
  for (const key of keys.slice().reverse()) reordered[key] = caveman[key];
  installed.mcp.caveman = reordered;
  writeFileSync(configPath, JSON.stringify(installed, null, 2) + "\n");

  const status = await run(["status"], fx.env);
  assert.equal(status.code, 0, status.stderr);
  assert.doesNotMatch(status.stdout + status.stderr, /MCP recovery missing/);
});

test("status reports native OpenCode MCP recovery missing when its registration is removed", async () => {
  const fx = fixture();
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });

  const configPath = join(configDir, "opencode.json");
  writeFileSync(configPath, JSON.stringify({}) + "\n");

  const enabled = await run(["enable", "opencode"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);

  const installed = JSON.parse(readFileSync(configPath, "utf8"));
  delete installed.mcp.caveman;
  writeFileSync(configPath, JSON.stringify(installed, null, 2) + "\n");

  const status = await run(["status"], fx.env);
  assert.equal(status.code, 0, status.stderr);

  // The broken registration degrades the wiring, and the grid says so.
  assert.match(status.stdout, /^ {2}on {2}output .* degraded /m);
});

test("doctor stops attesting MCP recovery when the registered binary cannot launch (#1392)", async () => {
  const fx = fixture();
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "opencode.json"), JSON.stringify({}) + "\n");

  const registered = join(fx.home, "bin", "caveman-mcp");
  // An equally valid second copy, resolvable through CAVEMAN_MCP_BIN. The
  // global probe keeps succeeding on it, which is what made this invisible:
  // it answers "some compatible binary exists here", not "the registered
  // command can launch".
  const other = join(fx.home, "bin", "caveman-mcp-b");
  writeFileSync(other, readFileSync(registered), { mode: 0o755 });
  chmodSync(other, 0o755);

  const enabled = await run(["enable", "opencode"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const healthy = JSON.parse((await run(["doctor", "opencode"], fx.env)).stdout);
  assert.equal(healthy.components.mcp_recovery, true, "a registration that can launch is recovery");
  assert.equal(healthy.state, "installed");
  const registration = JSON.parse(readFileSync(join(configDir, "opencode.json"), "utf8")).mcp.caveman;

  // The registration and its journal stay exactly as enable wrote them in both
  // cases below; only the command they name stops being launchable.
  const env = { ...fx.env, CAVEMAN_MCP_BIN: other };
  for (const [label, breakIt] of [
    ["missing", () => renameSync(registered, `${registered}.away`)],
    ["not executable", () => { renameSync(`${registered}.away`, registered); chmodSync(registered, 0o644); }],
  ]) {
    breakIt();
    const broken = JSON.parse((await run(["doctor", "opencode"], env)).stdout);
    assert.deepEqual(
      JSON.parse(readFileSync(join(configDir, "opencode.json"), "utf8")).mcp.caveman,
      registration,
      `${label}: doctor must not rewrite or adopt the registration`,
    );
    assert.equal(broken.components.mcp_recovery, false, `${label}: a registration that cannot launch is not recovery`);
    assert.equal(broken.state, "degraded", `${label}: state must say so`);
  }
});

test("status agrees with doctor on MCP recovery when only Gemini or only Pi is wired", async () => {
  for (const agent of ["gemini", "pi"]) {
    const fx = fixture();
    const env = { ...fx.env };
    if (agent === "pi") {
      writeFileSync(join(fx.home, "bin", "pi"), "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'pi 1.0.0'; fi\n", { mode: 0o755 });
      env.CAVEMAN_PI_EXTENSION = join(fx.home, "pi-extension.mjs");
      writeFileSync(env.CAVEMAN_PI_EXTENSION, "export default function cavemanPiFixture() {}\n");
    }
    const enabled = await run(["enable", agent], env);
    assert.equal(enabled.code, 0, enabled.stderr);
    const doctor = JSON.parse((await run(["doctor", agent], env)).stdout);
    assert.equal(doctor.components.mcp_recovery, true, `${agent}: doctor reports MCP recovery on`);
    const status = await run(["status", "--json"], env);
    assert.equal(status.code, 0, status.stderr);
    assert.deepEqual(JSON.parse(status.stdout).off_states.map((state) => state.id).filter((id) => id === "mcp-missing"), [], `${agent}: status must not call recovery missing`);
  }
});

// #1444: OpenCode keeps routing metadata separate from the public event. Its
// bus resolves a locationless session event through that session's owner and
// then filters each location subscription using the routing snapshot, so an
// event delivered to THIS plugin instance without a public `location` is
// already ours — `session.deleted` publishes only `{ sessionID }`. Dropping it
// skipped SessionEnd and left the session's context cached until the plugin was
// disposed. A MISMATCHED location is still somebody else's and stays dropped.
test("the V2 opencode plugin acts on a locationless session.deleted and still ignores another project", async () => {
  const fx = fixture({ opencodeVersion: "opencode 2.0.7" });
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "opencode.json"), JSON.stringify({}) + "\n");
  const enabled = await run(["enable", "opencode"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const pluginPath = join(configDir, "plugins", "caveman-native.js");
  const pluginModule = await import(`${pathToFileURL(pluginPath).href}?test=${Date.now()}`);

  const sessionHooks = new Map();
  const scripted = [
    { type: "session.created", location: { directory: fx.home }, data: { sessionID: "oc2-del" } },
    // Routed here by the host with no public location — ours.
    { type: "session.deleted", data: { sessionID: "oc2-del" } },
    // Another project's session, located elsewhere — never ours.
    { type: "session.created", location: { directory: "/elsewhere" }, data: { sessionID: "oc2-other" } },
    { type: "session.deleted", location: { directory: "/elsewhere" }, data: { sessionID: "oc2-other" } },
  ];
  const fakeCtx = {
    location: { directory: fx.home, workspaceID: undefined },
    event: { async *subscribe() { for (const event of scripted) yield event; } },
    session: { hook: async (name, cb) => { sessionHooks.set(name, cb); return { dispose: async () => {} }; } },
    tool: { hook: async () => ({ dispose: async () => {} }) },
  };
  const readCapture = () => readFileSync(fx.env.CAVE_NATIVE_CAPTURE, "utf8").trim().split("\n").filter(Boolean)
    .map((line) => JSON.parse(Buffer.from(line, "base64").toString("utf8")));
  const flush = async () => { for (let i = 0; i < 25; i++) await new Promise((r) => setImmediate(r)); };
  const previousCapture = process.env.CAVE_NATIVE_CAPTURE;
  process.env.CAVE_NATIVE_CAPTURE = fx.env.CAVE_NATIVE_CAPTURE;
  writeFileSync(fx.env.CAVE_NATIVE_CAPTURE, "");
  try {
    const cleanup = await pluginModule.default.setup(fakeCtx);
    await flush();
    assert.deepEqual(readCapture().map((item) => [item.event_name, item.session_id]), [
      ["SessionStart", "oc2-del"],
      ["SessionEnd", "oc2-del"],
    ], "the locationless deletion must end the session; the other project must be untouched");

    // The cached context went with it: asking for context again re-runs
    // SessionStart rather than replaying a deleted session's stale text.
    writeFileSync(fx.env.CAVE_NATIVE_CAPTURE, "");
    await sessionHooks.get("context")({ sessionID: "oc2-del", system: [] });
    assert.deepEqual(readCapture().map((item) => item.event_name), ["SessionStart"],
      "the deleted session's cached context must be gone");

    // Disposal must not send a second SessionEnd for a session already ended.
    writeFileSync(fx.env.CAVE_NATIVE_CAPTURE, "");
    await cleanup?.();
    await flush();
    assert.deepEqual(readCapture().map((item) => [item.event_name, item.session_id]), [
      ["SessionEnd", "oc2-del"],
    ], "only the session re-created by the context call remains to end");
  } finally {
    if (previousCapture === undefined) delete process.env.CAVE_NATIVE_CAPTURE;
    else process.env.CAVE_NATIVE_CAPTURE = previousCapture;
  }
});

// #1443: a host process can serve a project that is not its own launch
// directory. Neither generated adapter passed that project directory on, so
// `native-hook` saw no cwd in its payload and inherited the subprocess's —
// nativeRuntimeRequest then fell back to process.cwd() and stamped the wrong
// repository onto the native session. V1 discarded its factory context
// entirely; V2 received ctx.location.directory and never used it.
for (const { major, version } of [{ major: 1, version: "opencode 1.19.5" }, { major: 2, version: "opencode 2.0.7" }]) {
  test(`the generated opencode V${major} plugin carries the host project cwd into native calls`, async () => {
    const fx = fixture({ opencodeVersion: version });
    const configDir = join(fx.home, ".config", "opencode");
    mkdirSync(configDir, { recursive: true });
    writeFileSync(join(configDir, "opencode.json"), JSON.stringify({}) + "\n");
    const enabled = await run(["enable", "opencode"], fx.env);
    assert.equal(enabled.code, 0, enabled.stderr);

    // The project the host serves — deliberately neither this test process's
    // cwd nor the fixture home the plugin was installed under.
    const project = realpathSync(mkdtempSync(join(tmpdir(), "cave-oc-project-")));
    const cwdLog = join(fx.home, "native-cwd.log");
    const pluginPath = join(configDir, "plugins", "caveman-native.js");
    const pluginModule = await import(`${pathToFileURL(pluginPath).href}?test=${Date.now()}`);

    const readCapture = () => readFileSync(fx.env.CAVE_NATIVE_CAPTURE, "utf8").trim().split("\n").filter(Boolean)
      .map((line) => JSON.parse(Buffer.from(line, "base64").toString("utf8")));
    const readCwds = () => readFileSync(cwdLog, "utf8").trim().split("\n").filter(Boolean);
    const flush = async () => { for (let i = 0; i < 25; i++) await new Promise((r) => setImmediate(r)); };
    const previous = [process.env.CAVE_NATIVE_CAPTURE, process.env.CAVE_NATIVE_CWD_CAPTURE];
    process.env.CAVE_NATIVE_CAPTURE = fx.env.CAVE_NATIVE_CAPTURE;
    process.env.CAVE_NATIVE_CWD_CAPTURE = cwdLog;
    writeFileSync(fx.env.CAVE_NATIVE_CAPTURE, "");
    writeFileSync(cwdLog, "");
    try {
      if (major === 1) {
        // The V1 plugin context names the project as `directory`.
        const hooks = await pluginModule.CavemanNative({ directory: project });
        await hooks.event({ event: { type: "session.created", properties: { sessionID: "oc-cwd" } } });
        await hooks["tool.execute.before"]({ tool: "bash", sessionID: "oc-cwd" }, { args: { command: "git status" } });
      } else {
        const toolHooks = new Map();
        const scripted = [{ type: "session.created", location: { directory: project }, data: { sessionID: "oc-cwd" } }];
        await pluginModule.default.setup({
          location: { directory: project, workspaceID: undefined },
          event: { async *subscribe() { for (const event of scripted) yield event; } },
          session: { hook: async () => ({ dispose: async () => {} }) },
          tool: { hook: async (name, cb) => { toolHooks.set(name, cb); return { dispose: async () => {} }; } },
        });
        await flush();
        await toolHooks.get("execute.before")({ tool: "shell", sessionID: "oc-cwd", input: { command: "git status" } });
      }

      const payloads = readCapture();
      assert.ok(payloads.length >= 1, "the native call must have been recorded");
      assert.equal(payloads[0].event_name, "SessionStart");
      assert.equal(payloads[0].cwd, project,
        "the payload must name the host's project directory, not the subprocess's");

      // And the subprocess itself runs there, so anything it resolves
      // relatively resolves against the project, not the launch directory.
      const cwds = readCwds();
      assert.ok(cwds.length >= 2, `expected a native and a shrink child: ${JSON.stringify(cwds)}`);
      for (const cwd of cwds) {
        assert.equal(realpathSync(cwd), project, "every generated child must run in the project directory");
      }
      assert.notEqual(project, realpathSync(process.cwd()), "the probe only means something from another cwd");
    } finally {
      for (const [key, value] of [["CAVE_NATIVE_CAPTURE", previous[0]], ["CAVE_NATIVE_CWD_CAPTURE", previous[1]]]) {
        if (value === undefined) delete process.env[key];
        else process.env[key] = value;
      }
    }
  });
}

for (const major of [1, 2]) {
  test(`OpenCode ${major} prompt hints persist with their user turn without changing the system prefix`, async () => {
    const fx = fixture({ opencodeVersion: `opencode ${major}.0.0` });
    const configDir = join(fx.home, ".config", "opencode");
    mkdirSync(configDir, { recursive: true });
    writeFileSync(join(configDir, "opencode.json"), "{}\n");
    const enabled = await run(["enable", "opencode"], fx.env);
    assert.equal(enabled.code, 0, enabled.stderr);
    writeFileSync(join(fx.home, "bin", "caveman"), `#!/usr/bin/env node
const fs = require("node:fs");
const input = JSON.parse(fs.readFileSync(0, "utf8") || "{}");
const event = process.argv[4];
const hint = event === "SessionStart" ? "Stable Caveman context"
  : event === "UserPromptSubmit" ? { bugfix: "Investigate the failing cache", feature: "Keep prior cache entries", general: "Inspect the supplied image" }[input.task_type]
  : event === "PreToolUse" ? "Advisory reuse hint from an older runtime"
  : undefined;
process.stdout.write(JSON.stringify({ hookSpecificOutput: { additionalContext: hint } }));
`, { mode: 0o755 });
    const pluginURL = pathToFileURL(join(configDir, "plugins", "caveman-native.js")).href;
    const connect = async (tag) => {
      const mod = await import(`${pluginURL}?cache-prefix=${tag}`);
      if (major === 1) {
        const hooks = await mod.CavemanNative();
        return {
          prompt: async (messageID, text) => {
            const message = { message: { id: messageID }, parts: [
              { id: "prt_f00000000000aaaaaaaaaaaaaa", type: "text", text },
              { id: "prt_f00000000001bbbbbbbbbbbbbb", type: "file", mime: "image/png", url: "data:image/png;base64,AAAA" },
            ] };
            await hooks["chat.message"]({ sessionID: "cache-session", messageID }, message);
            assert.equal(message.parts[0].text, text, "the original user text stays intact");
            assert.equal(message.parts[1].type, "file", "multimodal parts stay intact");
            return message;
          },
          replay: async (message) => hooks["chat.message"]({ sessionID: "cache-session" }, message),
          tool: async (failed) => {
            const input = { tool: "read", sessionID: "cache-session", callID: failed ? "failed-read" : "read" };
            const before = { args: { filePath: "source.ts" } };
            await hooks["tool.execute.before"](input, before);
            assert.deepEqual(before.args, { filePath: "source.ts" });
            if (failed) return; // V1 does not invoke execute.after for errors.
            const after = { title: "Read source", output: "exact tool output", metadata: { keep: true } };
            await hooks["tool.execute.after"]({ ...input, args: before.args }, after);
            assert.deepEqual(after, { title: "Read source", output: "exact tool output", metadata: { keep: true } });
          },
          system: async () => {
            const output = { system: ["Host system"] };
            await hooks["experimental.chat.system.transform"]({ sessionID: "cache-session" }, output);
            return output.system;
          },
          cleanup: hooks.dispose,
        };
      }
      const hooks = new Map();
      const toolHooks = new Map();
      const cleanup = await mod.default.setup({
        location: { directory: fx.home },
        event: { async *subscribe() {} },
        session: { hook: async (name, cb) => { hooks.set(name, cb); } },
        tool: { hook: async (name, cb) => { toolHooks.set(name, cb); } },
      });
      return {
        prompt: async (messageID, text) => {
          const message = { sessionID: "cache-session", messageID, metadata: { keep: true }, prompt: { text, files: [{ uri: "file:///image.png" }] } };
          await hooks.get("prompt")(message);
          assert.ok(message.prompt.text.startsWith(text));
          assert.deepEqual(message.prompt.files, [{ uri: "file:///image.png" }]);
          assert.equal(message.metadata.keep, true);
          return message;
        },
        replay: hooks.get("prompt"),
        tool: async (failed) => {
          const input = { tool: "read", sessionID: "cache-session", id: failed ? "failed-read" : "read", input: { filePath: "source.ts" } };
          await toolHooks.get("execute.before")(input);
          assert.deepEqual(input.input, { filePath: "source.ts" });
          const after = failed ? { ...input, status: "error", error: { message: "exact tool error" } }
            : { ...input, status: "completed", result: { content: "exact tool output", metadata: { keep: true } } };
          const original = JSON.stringify(after);
          await toolHooks.get("execute.after")(after);
          assert.equal(JSON.stringify(after), original);
        },
        system: async () => {
          const event = { sessionID: "cache-session", system: [{ type: "text", text: "Host system" }] };
          await hooks.get("context")(event);
          return event.system;
        },
        cleanup,
      };
    };
    const initial = await connect("initial");
    const system = await initial.system();
    const first = await initial.prompt("msg_first", "fix cache");
    assert.match(JSON.stringify(first), /Investigate the failing cache/);
    if (major === 1) {
      assert.equal(first.parts[2].synthetic, true);
      assert.equal(first.parts[2].messageID, "msg_first");
      assert.equal(first.parts[2].sessionID, "cache-session");
      assert.match(first.parts[2].id, /^prt_/);
      assert.deepEqual([...first.parts].sort((a, b) => a.id.localeCompare(b.id)), first.parts,
        "persisted part ordering must keep guidance after all existing parts, even with clock skew");
    }
    assert.deepEqual(await initial.system(), system, "a fresh hint must not change the system prefix");
    assert.deepEqual(await initial.system(), system, "a repeated request must keep the same prefix");
    const firstBytes = JSON.stringify(first);
    await initial.replay(first);
    assert.equal(JSON.stringify(first), firstBytes, "duplicate hook admission cannot append another hint");
    const second = await initial.prompt("msg_second", "add test coverage");
    assert.match(JSON.stringify(second), /Keep prior cache entries/);
    assert.equal(JSON.stringify(first), firstBytes, "new hints cannot replace earlier history");
    assert.deepEqual(await initial.system(), system);
    const quiet = await initial.prompt("msg_quiet", "verify cache");
    assert.doesNotMatch(JSON.stringify(quiet), /Investigate the failing cache|Keep prior cache entries/);
    assert.equal(JSON.stringify(first), firstBytes, "a missing hint cannot remove earlier history");
    assert.deepEqual(await initial.system(), system);
    const imageOnly = await initial.prompt("msg_image", "");
    assert.match(JSON.stringify(imageOnly), /Inspect the supplied image/,
      "the documented empty-text file prompt still receives guidance");
    for (const failed of [false, true]) {
      await initial.tool(failed);
      assert.deepEqual(await initial.system(), system, "tool hints cannot invalidate the system prefix");
      assert.deepEqual(await initial.system(), system, "a missing tool hint cannot change a repeated request");
    }
    const savedHistory = JSON.parse(JSON.stringify([first, second, quiet, imageOnly]));
    await initial.cleanup();
    const resumed = await connect("reload");
    assert.deepEqual(await resumed.system(), system);
    await resumed.replay(savedHistory[0]);
    assert.deepEqual([first, second, quiet, imageOnly], savedHistory,
      "saved hook output retains its hints without duplicate admission after plugin reload");
    await resumed.cleanup();
  });
}

test("enable opencode on major 2 writes a V2 plugin whose setup hooks round-trip native calls", async () => {
  const fx = fixture({ opencodeVersion: "opencode 2.0.7" });
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "opencode.json"), JSON.stringify({}) + "\n");

  const enabled = await run(["enable", "opencode"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const pluginPath = join(configDir, "plugins", "caveman-native.js");
  const plugin = readFileSync(pluginPath, "utf8");
  assert.match(plugin, /caveman:native-opencode/);
  assert.match(plugin, /id: "caveman-native"/, "the V2 plugin must carry a stable id (#1083)");
  assert.match(plugin, /async setup\(ctx\)/);
  assert.doesNotMatch(plugin, /export const CavemanNative/, "no V1 hook map on an OpenCode 2 host");
  const syntax = spawnSync(process.execPath, ["--check", pluginPath], { encoding: "utf8" });
  assert.equal(syntax.status, 0, syntax.stderr);

  const pluginModule = await import(`${pathToFileURL(pluginPath).href}?test=${Date.now()}`);
  assert.equal(pluginModule.default.id, "caveman-native");
  assert.equal(typeof pluginModule.default.setup, "function");

  const sessionHooks = new Map();
  const toolHooks = new Map();
  const scripted = [
    { type: "session.created", location: { directory: fx.home }, data: { sessionID: "oc2-1" } },
    { type: "session.created", location: { directory: "/elsewhere" }, data: { sessionID: "oc2-x" } },
    { type: "session.idle", location: { directory: fx.home }, data: { sessionID: "oc2-1" } },
    { type: "session.compaction.ended", location: { directory: fx.home }, data: { sessionID: "oc2-1" } },
    { type: "session.deleted", location: { directory: fx.home }, data: { sessionID: "oc2-1" } },
  ];
  const fakeCtx = {
    location: { directory: fx.home, workspaceID: undefined },
    event: { async *subscribe() { for (const event of scripted) yield event; } },
    session: { hook: async (name, cb) => { sessionHooks.set(name, cb); return { dispose: async () => {} }; } },
    tool: { hook: async (name, cb) => { toolHooks.set(name, cb); return { dispose: async () => {} }; } },
  };
  const readCapture = () => readFileSync(fx.env.CAVE_NATIVE_CAPTURE, "utf8").trim().split("\n").filter(Boolean)
    .map((line) => JSON.parse(Buffer.from(line, "base64").toString("utf8")));
  const flush = async () => { for (let i = 0; i < 25; i++) await new Promise((r) => setImmediate(r)); };
  const previousCapture = process.env.CAVE_NATIVE_CAPTURE;
  process.env.CAVE_NATIVE_CAPTURE = fx.env.CAVE_NATIVE_CAPTURE;
  writeFileSync(fx.env.CAVE_NATIVE_CAPTURE, "");
  try {
    const cleanup = await pluginModule.default.setup(fakeCtx);
    assert.deepEqual([...sessionHooks.keys()].sort(), ["compaction", "context", "experimental.idle", "prompt"]);
    assert.deepEqual([...toolHooks.keys()].sort(), ["execute.after", "execute.before"]);
    await flush();
    assert.deepEqual(readCapture().map((item) => [item.event_name, item.session_id]), [
      ["SessionStart", "oc2-1"],
      ["Stop", "oc2-1"],
      ["PostCompact", "oc2-1"],
      ["SessionEnd", "oc2-1"],
    ]);

    writeFileSync(fx.env.CAVE_NATIVE_CAPTURE, "");
    await sessionHooks.get("experimental.idle")({ sessionID: "oc2-idle" });
    assert.deepEqual(readCapture().map((item) => [item.event_name, item.session_id]), [
      ["Stop", "oc2-idle"],
    ]);

    writeFileSync(fx.env.CAVE_NATIVE_CAPTURE, "");
    const firstPrompt = { sessionID: "oc2-2", prompt: { text: "Yes, add billing support" } };
    const secondPrompt = { sessionID: "oc2-2", prompt: { text: "fix that" } };
    await sessionHooks.get("prompt")(firstPrompt);
    await sessionHooks.get("prompt")(secondPrompt);
    assert.match(firstPrompt.prompt.text, /^Yes, add billing support\n\n/);
    assert.match(firstPrompt.prompt.text, /prompt hint fixture/);
    assert.match(secondPrompt.prompt.text, /^fix that\n\n/);
    assert.match(secondPrompt.prompt.text, /prompt hint fixture/);
    const profiles = readCapture();
    assert.equal(profiles.length, 2, JSON.stringify(profiles));
    assert.equal(profiles[0].task_continuation, false);
    assert.equal(profiles[1].task_continuation, true);

    const system = { sessionID: "oc2-2", system: [] };
    await sessionHooks.get("context")(system);
    assert.deepEqual(system.system, [
      { type: "text", text: "Caveman Core fixture" },
    ]);
    const once = { sessionID: "oc2-2", system: [] };
    await sessionHooks.get("context")(once);
    assert.deepEqual(once.system, [{ type: "text", text: "Caveman Core fixture" }]);

    const shrinkable = { tool: "shell", sessionID: "oc2-2", input: { command: "git status" } };
    await toolHooks.get("execute.before")(shrinkable);
    assert.equal(shrinkable.input.command, "caveman shrink -- git status");
    const legacy = { tool: "bash", sessionID: "oc2-2", input: { command: "git status" } };
    await toolHooks.get("execute.before")(legacy);
    assert.equal(legacy.input.command, "caveman shrink -- git status");
    const other = { tool: "read", sessionID: "oc2-2", input: { filePath: "x" } };
    await toolHooks.get("execute.before")(other);
    assert.deepEqual(other.input, { filePath: "x" });

    const replaced = { status: "completed", tool: "shell", sessionID: "oc2-2", input: {}, result: { content: "large exact output" } };
    await toolHooks.get("execute.after")(replaced);
    assert.equal(replaced.result.content, "[CommandResult] full: ccr://fixture");
    const failed = { status: "error", tool: "shell", sessionID: "oc2-2", error: { message: "x" } };
    await toolHooks.get("execute.after")(failed);
    assert.equal(failed.result, undefined);

    writeFileSync(fx.env.CAVE_NATIVE_CAPTURE, "");
    const compacting = { sessionID: "oc2-3", system: [] };
    await sessionHooks.get("compaction")(compacting);
    assert.deepEqual(compacting.system, [{ type: "text", text: "Caveman Core fixture" }]);
    assert.deepEqual(readCapture().map((item) => [item.event_name, item.session_id]), [
      ["PreCompact", "oc2-3"],
      ["SessionStart", "oc2-3"],
    ]);

    writeFileSync(fx.env.CAVE_NATIVE_CAPTURE, "");
    await cleanup();
    assert.deepEqual(readCapture().map((item) => [item.event_name, item.session_id]).sort(), [
      ["SessionEnd", "oc2-2"],
      ["SessionEnd", "oc2-3"],
    ]);
  } finally {
    if (previousCapture === undefined) delete process.env.CAVE_NATIVE_CAPTURE;
    else process.env.CAVE_NATIVE_CAPTURE = previousCapture;
  }
});

test("the V2 plugin reports a completed-model turn boundary exactly once (#1539)", async () => {
  // OpenCode V2 has no "session.idle" bus event at all: its session-event
  // schema names 54 session events and not one of them is idle. Completed
  // model work reaches a plugin only through the session "experimental.idle"
  // hook, which the host triggers at the point the session WOULD go idle and
  // deliberately skips for control-only drains such as a manual compaction.
  // Without a handler the V2 adapter emitted no Stop at all, so nothing
  // downstream ever saw a turn end on that host (#1539).
  //
  // The risk in fixing it is double counting, which is worse than missing a
  // boundary because the accounting silently inflates. So this also pins the
  // ordering guard: the host calls the hook BEFORE the drain completes, so a
  // bus "session.idle" from any 2.x host that does still publish one is the
  // same boundary arriving second, and must not add a second Stop.
  const fx = fixture({ opencodeVersion: "opencode 2.0.7" });
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "opencode.json"), JSON.stringify({}) + "\n");

  const enabled = await run(["enable", "opencode"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const pluginPath = join(configDir, "plugins", "caveman-native.js");
  const pluginModule = await import(`${pathToFileURL(pluginPath).href}?test=${Date.now()}`);

  const sessionHooks = new Map();
  let publish = () => {};
  const bus = [];
  const fakeCtx = {
    location: { directory: fx.home, workspaceID: undefined },
    event: {
      async *subscribe() {
        // A bus this test drives by hand, so an idle event can be delivered
        // after the hook has fired for the same boundary.
        while (true) {
          if (bus.length) { yield bus.shift(); continue; }
          const next = await new Promise((resolve) => { publish = resolve; });
          if (next === null) return;
          yield next;
        }
      },
    },
    session: { hook: async (name, cb) => { sessionHooks.set(name, cb); return { dispose: async () => {} }; } },
    tool: { hook: async (name, cb) => { return { dispose: async () => {} }; } },
  };
  const readCapture = () => readFileSync(fx.env.CAVE_NATIVE_CAPTURE, "utf8").trim().split("\n").filter(Boolean)
    .map((line) => JSON.parse(Buffer.from(line, "base64").toString("utf8")));
  const flush = async () => { for (let i = 0; i < 25; i++) await new Promise((r) => setImmediate(r)); };
  const previousCapture = process.env.CAVE_NATIVE_CAPTURE;
  process.env.CAVE_NATIVE_CAPTURE = fx.env.CAVE_NATIVE_CAPTURE;
  writeFileSync(fx.env.CAVE_NATIVE_CAPTURE, "");
  try {
    await pluginModule.default.setup(fakeCtx);
    assert.ok(sessionHooks.has("experimental.idle"),
      "the V2 adapter must handle the hook the host actually calls at a completed-model boundary");

    // One completed-model boundary → one Stop, carrying the instance session id.
    await sessionHooks.get("experimental.idle")({ sessionID: "idle-1", background: [] });
    await flush();
    assert.deepEqual(readCapture().map((item) => [item.event_name, item.session_id]), [["Stop", "idle-1"]]);

    // The same boundary arriving a second time over the bus is not a new turn.
    writeFileSync(fx.env.CAVE_NATIVE_CAPTURE, "");
    publish({ type: "session.idle", location: { directory: fx.home }, data: { sessionID: "idle-1" } });
    await flush();
    assert.deepEqual(readCapture(), [],
      "a bus session.idle after the hook has spoken is the same boundary, not a second turn");

    // A later continuation turn is a real boundary and must still be reported.
    await sessionHooks.get("experimental.idle")({ sessionID: "idle-1", background: [] });
    await flush();
    assert.deepEqual(readCapture().map((item) => [item.event_name, item.session_id]), [["Stop", "idle-1"]],
      "a continuation turn reaching the hook again is a new boundary");

    // An idle callback without a usable session id names no turn.
    writeFileSync(fx.env.CAVE_NATIVE_CAPTURE, "");
    await sessionHooks.get("experimental.idle")({ background: [] });
    await sessionHooks.get("experimental.idle")({ sessionID: "" });
    await sessionHooks.get("experimental.idle")(undefined);
    await flush();
    assert.deepEqual(readCapture(), []);
  } finally {
    publish(null);
    if (previousCapture === undefined) delete process.env.CAVE_NATIVE_CAPTURE;
    else process.env.CAVE_NATIVE_CAPTURE = previousCapture;
  }
});

 test("enable opencode with an unreadable version writes a plugin both majors load, and doctor names it", async () => {
  // On a loaded machine `opencode --version` missed the probe timeout: doctor
  // called the host "unavailable", and enable fell back to the V1 hook map,
  // which OpenCode 2 refuses to load ("must export a default definition with
  // an id"). Guessing V2 instead is no better: #1081 saw a live 1.18.31 host
  // read as unknown too. So an unknown version gets the one file both load.
  const fx = fixture();
  writeFileSync(join(fx.home, "bin", "opencode"), "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then sleep 5; echo 'opencode 2.0.22'; fi\n", { mode: 0o755 });
  const env = { ...fx.env, CAVE_BINARY_PROBE_TIMEOUT_MS: "3000" };
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "opencode.json"), JSON.stringify({}) + "\n");

  const enabled = await run(["enable", "opencode"], env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const pluginPath = join(configDir, "plugins", "caveman-native.js");
  const syntax = spawnSync(process.execPath, ["--check", pluginPath], { encoding: "utf8" });
  assert.equal(syntax.status, 0, syntax.stderr);
  const plugin = await import(`${pathToFileURL(pluginPath).href}?test=${Date.now()}`);
  assert.equal(plugin.default.id, "caveman-native");
  assert.equal(plugin.default.server, plugin.CavemanNative, "OpenCode 1.18.29+ loads default.server, the V1 hook map");
  assert.equal(typeof plugin.default.setup, "function", "OpenCode 2 loads default.setup");
  assert.equal(await plugin.default.setup({}), undefined, "OpenCode 1.x calls setup with no session API; it must do nothing");
  // On OpenCode 2 setup runs on the V1 helpers it shares, regex escapes included.
  const hooks = new Map();
  const previousCapture = process.env.CAVE_NATIVE_CAPTURE;
  process.env.CAVE_NATIVE_CAPTURE = fx.env.CAVE_NATIVE_CAPTURE;
  writeFileSync(fx.env.CAVE_NATIVE_CAPTURE, "");
  try {
    await plugin.default.setup({
      location: { directory: fx.home },
      event: { async *subscribe() {} },
      session: { hook: async (name, cb) => { hooks.set(name, cb); } },
      tool: { hook: async () => {} },
    });
    await hooks.get("prompt")({ sessionID: "dual-1", prompt: { text: "please continue" } });
    const [profile] = readFileSync(fx.env.CAVE_NATIVE_CAPTURE, "utf8").trim().split("\n").map((line) => JSON.parse(Buffer.from(line, "base64").toString("utf8")));
    assert.equal(profile.task_continuation, true);
    const system = { sessionID: "dual-1", system: [] };
    await hooks.get("context")(system);
    assert.equal(system.system[0]?.text, "Caveman Core fixture");
  } finally {
    if (previousCapture === undefined) delete process.env.CAVE_NATIVE_CAPTURE;
    else process.env.CAVE_NATIVE_CAPTURE = previousCapture;
  }

  const doctor = await run(["doctor", "opencode"], env);
  assert.equal(doctor.code, 0, doctor.stdout);
  const result = JSON.parse(doctor.stdout);
  assert.equal(result.state, "installed", "a slow host is not an unavailable one");
  assert.equal(result.version_probe_error, "version_probe_timeout");
  assert.match(result.warnings.join("\n"), /could not read the opencode version/);
});

test("doctor reports opencode degraded after the host upgrades past the installed plugin API", async () => {
  // The plugin API is chosen while building native mutations, so a V1 install
  // stays on disk after the host becomes V2 — and `caveman opencode` skips
  // enableNative whenever a journal exists, by design (status probes spawn
  // subprocesses). That makes doctor the repair door for this drift, exactly
  // as the comment on that skip says. Before this check, doctor compared
  // journaled bytes and pack version only, never the installed plugin API
  // against the current host major, so it called a plugin OpenCode 2 refuses
  // to load "installed".
  const fx = fixture({ opencodeVersion: "opencode 1.18.31" });
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "opencode.json"), JSON.stringify({}) + "\n");

  assert.equal((await run(["enable", "opencode"], fx.env)).code, 0);
  const pluginPath = join(configDir, "plugins", "caveman-native.js");
  assert.match(readFileSync(pluginPath, "utf8"), /export const CavemanNative/, "V1 host gets the V1 plugin");
  assert.equal(JSON.parse((await run(["doctor", "opencode"], fx.env)).stdout).state, "installed");

  // The user upgrades OpenCode. Nothing else changes: same journal, same bytes.
  writeFileSync(join(fx.home, "bin", "opencode"),
    `#!/bin/sh\nif [ "$1" = "--version" ]; then echo 'opencode 2.0.7'; fi\n`, { mode: 0o755 });

  const doctor = await run(["doctor", "opencode"], fx.env);
  assert.notEqual(doctor.code, 0, "a plugin the host cannot load must not report healthy");
  const result = JSON.parse(doctor.stdout);
  assert.equal(result.state, "degraded");
  assert.equal(result.components.lifecycle_hooks, false);
  assert.equal(result.repair, "caveman doctor opencode --fix");

  assert.equal((await run(["doctor", "opencode", "--fix"], fx.env)).code, 0);
  assert.match(readFileSync(pluginPath, "utf8"), /async setup\(ctx\)/, "--fix regenerates against the new host major");
  assert.equal(JSON.parse((await run(["doctor", "opencode"], fx.env)).stdout).state, "installed");
});

// The opencode plugin file is ONE path both majors read, so "which major is
// this host" is the wrong question whenever two majors are installed. @opencode/cli
// publishes `opencode` and `opencode2` from the same package, and a 1.x left on
// PATH for other projects wins the first-found probe: the gate saw major 1,
// emitted the V1 hook map, and OpenCode 2 rejected it with
// `PluginModule.LoadError: ... Missing key at ["default"]` (#1316).
test("enable opencode emits the dual-major plugin when two opencode majors are installed", async () => {
  const fx = fixture({ opencodeVersion: "opencode 1.19.3", opencode2Version: "opencode 2.0.26" });
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "opencode.json"), JSON.stringify({}) + "\n");

  const enabled = await run(["enable", "opencode"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const pluginPath = join(configDir, "plugins", "caveman-native.js");
  const plugin = readFileSync(pluginPath, "utf8");
  // Both entrypoints, because both hosts load this one file.
  assert.match(plugin, /export const CavemanNative/, "a 1.x host on this machine still needs the V1 hook map");
  assert.match(plugin, /async setup\(ctx\)/, "the 2.x host needs the V2 setup, or it refuses to load the file");
  assert.match(plugin, /id: "caveman-native"/, "V2 requires the default export to carry an id");
  const syntax = spawnSync(process.execPath, ["--check", pluginPath], { encoding: "utf8" });
  assert.equal(syntax.status, 0, syntax.stderr);

  // A file both majors load is current for this host, so doctor must not call
  // the install degraded and send the user into a --fix loop.
  const doctor = await run(["doctor", "opencode"], fx.env);
  assert.equal(doctor.code, 0, doctor.stderr);
  assert.equal(JSON.parse(doctor.stdout).state, "installed");
});

for (const versions of [
  { opencodeVersion: "version unreadable", opencode2Version: "opencode 2.0.26" },
  { opencodeVersion: "opencode 1.19.3", opencode2Version: "version unreadable" },
]) {
  test(`enable opencode preserves both APIs when one installed binary has no readable version (${versions.opencodeVersion})`, async () => {
    const fx = fixture(versions);
    try {
      assert.equal((await run(["enable", "opencode"], fx.env)).code, 0);
      const pluginPath = join(fx.home, ".config", "opencode", "plugins", "caveman-native.js");
      const plugin = await import(`${pathToFileURL(pluginPath).href}?test=${Date.now()}`);
      assert.equal(typeof plugin.CavemanNative, "function", "the unreadable binary may be 1.x");
      assert.equal(plugin.default?.server, plugin.CavemanNative);
      assert.equal(typeof plugin.default?.setup, "function", "the unreadable binary may be 2.x");
      assert.equal(await plugin.default.setup({}), undefined, "V1's context must not call V2 hooks");
      const hooks = await plugin.CavemanNative();
      assert.equal(typeof hooks["tool.execute.before"], "function");
      assert.equal(JSON.parse((await run(["doctor", "opencode"], fx.env)).stdout).state, "installed");
    } finally { rmSync(fx.home, { recursive: true, force: true }); }
  });
}

test("doctor repairs a single-API opencode plugin when an unreadable second binary appears", async () => {
  const fx = fixture({ opencodeVersion: "opencode 1.19.3" });
  try {
    assert.equal((await run(["enable", "opencode"], fx.env)).code, 0);
    writeFileSync(join(fx.home, "bin", "opencode2"), "#!/bin/sh\nexit 0\n", { mode: 0o755 });
    const doctor = await run(["doctor", "opencode"], fx.env);
    assert.notEqual(doctor.code, 0, "the unreadable binary cannot vouch for a V1-only file");
    assert.equal(JSON.parse(doctor.stdout).components.lifecycle_hooks, false);
    assert.equal((await run(["doctor", "opencode", "--fix"], fx.env)).code, 0);
    const pluginPath = join(fx.home, ".config", "opencode", "plugins", "caveman-native.js");
    const plugin = await import(`${pathToFileURL(pluginPath).href}?test=${Date.now()}`);
    assert.equal(plugin.default.server, plugin.CavemanNative);
    assert.equal(typeof plugin.default.setup, "function");
    assert.equal(JSON.parse((await run(["doctor", "opencode"], fx.env)).stdout).state, "installed");
  } finally { rmSync(fx.home, { recursive: true, force: true }); }
});

// With only `opencode2` on PATH, binOf fell back to binary_names[0] ("opencode"),
// which which() could not find — so the host read as binary_not_found and an
// OpenCode 2-only machine could not be enabled at all.
test("enable opencode finds a host installed only as opencode2", async () => {
  const fx = fixture({ opencode2Version: "opencode 2.0.26" });
  unlinkSync(join(fx.home, "bin", "opencode"));
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "opencode.json"), JSON.stringify({}) + "\n");

  const enabled = await run(["enable", "opencode"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const plugin = readFileSync(join(configDir, "plugins", "caveman-native.js"), "utf8");
  assert.match(plugin, /async setup\(ctx\)/, "a 2.x-only host gets the V2 plugin");
  assert.doesNotMatch(plugin, /export const CavemanNative/, "no V1 hook map when no 1.x is installed");
  assert.equal(JSON.parse((await run(["doctor", "opencode"], fx.env)).stdout).version, "opencode 2.0.26",
    "the opencode2 bin is the host doctor reports, not a binary_not_found");
});

// A V1-only install already on disk is NOT current on a machine that also runs
// 2.x, whichever binary the first-found probe happens to land on — that host
// refuses to load it. doctor is the documented repair door for this drift.
test("doctor flags a V1 opencode plugin once a second, 2.x bin appears", async () => {
  const fx = fixture({ opencodeVersion: "opencode 1.19.3" });
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "opencode.json"), JSON.stringify({}) + "\n");
  assert.equal((await run(["enable", "opencode"], fx.env)).code, 0);
  const pluginPath = join(configDir, "plugins", "caveman-native.js");
  assert.match(readFileSync(pluginPath, "utf8"), /export const CavemanNative/, "V1-only host gets the V1 plugin");
  assert.equal(JSON.parse((await run(["doctor", "opencode"], fx.env)).stdout).state, "installed");

  // The user installs @opencode/cli 2.x beside the 1.x they kept. `opencode`
  // still answers 1.19.3, so nothing the old single-binary probe looked at moved.
  writeFileSync(join(fx.home, "bin", "opencode2"),
    `#!/bin/sh\nif [ "$1" = "--version" ]; then echo 'opencode 2.0.26'; fi\n`, { mode: 0o755 });

  const doctor = await run(["doctor", "opencode"], fx.env);
  assert.notEqual(doctor.code, 0, "a plugin one installed host cannot load must not report healthy");
  assert.equal(JSON.parse(doctor.stdout).state, "degraded");
  assert.equal(JSON.parse(doctor.stdout).components.lifecycle_hooks, false);

  assert.equal((await run(["doctor", "opencode", "--fix"], fx.env)).code, 0);
  const repaired = readFileSync(pluginPath, "utf8");
  assert.match(repaired, /export const CavemanNative/, "--fix keeps the 1.x entrypoint that host still needs");
  assert.match(repaired, /async setup\(ctx\)/, "--fix adds the 2.x entrypoint");
  assert.equal(JSON.parse((await run(["doctor", "opencode"], fx.env)).stdout).state, "installed");
});

test("doctor flags an opencode install that predates the opencode-go route and --fix adds it", async () => {
  const fx = fixture();
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  const configPath = join(configDir, "opencode.json");
  writeFileSync(configPath, JSON.stringify({}) + "\n");
  assert.equal((await run(["enable", "opencode"], fx.env)).code, 0);

  // Rewind config and journal to what an enable before #1090 wrote.
  const config = JSON.parse(readFileSync(configPath, "utf8"));
  delete config.provider["opencode-go"];
  writeFileSync(configPath, JSON.stringify(config, null, 2) + "\n");
  const journalPath = join(fx.home, ".caveman", "integrations", "opencode.json");
  const journal = JSON.parse(readFileSync(journalPath, "utf8"));
  const op = journal.operations.find((item) => item.kind === "opencode-config");
  delete op.owned.routes["opencode-go"];
  delete op.owned.previous_routes["opencode-go"];
  writeFileSync(journalPath, JSON.stringify(journal, null, 2));

  const doctor = JSON.parse((await run(["doctor", "opencode"], fx.env)).stdout);
  assert.equal(doctor.state, "degraded");
  assert.equal(doctor.components.routing, false);
  assert.equal((await run(["doctor", "opencode", "--fix"], fx.env)).code, 0);
  assert.equal(JSON.parse(readFileSync(configPath, "utf8")).provider["opencode-go"].options.baseURL, "http://127.0.0.1:8787/w/opencode/compat/opencode-go/v1");
  assert.equal(JSON.parse((await run(["doctor", "opencode"], fx.env)).stdout).state, "installed");
});

test("enable/disable aider stays shallow, preserves native repo map, and restores config", async () => {
  const fx = fixture();
  const configPath = join(fx.home, ".aider.conf.yml");
  const before = [
    // An older Caveman route; the user's own endpoint is left as is (below).
    "openai-api-base: http://127.0.0.1:9999/w/aider/openai/v1",
    "read:",
    "  - USER_CONVENTIONS.md",
    "map-tokens: 2048",
    "",
  ].join("\n");
  writeFileSync(configPath, before);

  const aiderEnv = { ...fx.env, CAVEMAN_MCP_BIN: join(fx.home, "missing-mcp"), CAVEMAN_CORE: "off" };
  const enabled = await run(["enable", "aider"], aiderEnv);
  assert.equal(enabled.code, 0, enabled.stderr);
  assert.match(enabled.stderr, /shallow Caveman enabled/);
  assert.match(enabled.stderr, /lifecycle\/tool interception unavailable; Ledger observational/);
  assert.match(enabled.stderr, /Core .* static on; Aider cannot apply think\.core live/);
  const installed = readFileSync(configPath, "utf8");
  assert.match(installed, /openai-api-base: "http:\/\/127\.0\.0\.1:8787\/w\/aider\/openai\/v1"/);
  assert.match(installed, /USER_CONVENTIONS\.md/);
  assert.match(installed, /caveman:native-aider-core-read/);
  assert.match(installed, /map-tokens: 2048/);
  const corePath = join(fx.home, ".caveman", "packs", "aider", "CAVEMAN.md");
  assert.match(readFileSync(corePath, "utf8"), /caveman:native-aider-core/);

  const doctor = await run(["doctor", "aider"], aiderEnv);
  assert.equal(doctor.code, 0, doctor.stderr);
  const status = JSON.parse(doctor.stdout);
  assert.equal(status.state, "installed");
  assert.equal(status.integration_depth, "shallow");
  assert.equal(status.repository_map, "host_native_authoritative");
  assert.equal(status.ledger_mode, "observational");
  assert.equal(status.core_configured, false);
  assert.equal(status.core_supported, true);
  assert.equal(status.core_active, true);
  assert.equal(status.core_toggle_supported, false);
  assert.equal(status.core_source, "static_agent_read");
  assert.equal(status.coding_policy, "core-static");
  assert.equal(status.components.routing, true);
  assert.equal(status.components.core, true);
  assert.equal(status.components.lifecycle_hooks, false);
  assert.equal(status.components.mcp_recovery, false);
  assert.equal(status.capabilities.provider_proxy.active, true);
  assert.equal(status.capabilities.pre_tool.supported, false);

  writeFileSync(configPath, `${installed}later-user-option: keep\n`);
  const disabled = await run(["disable", "aider"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  const restored = readFileSync(configPath, "utf8");
  assert.match(restored, /openai-api-base: http:\/\/127\.0\.0\.1:9999\/w\/aider\/openai\/v1/);
  assert.match(restored, /USER_CONVENTIONS\.md/);
  assert.match(restored, /map-tokens: 2048/);
  assert.match(restored, /later-user-option: keep/);
  assert.doesNotMatch(restored, /caveman:native-aider|127\.0\.0\.1:8787/);
  assert.equal(existsSync(corePath), false);
});

// The generated opencode plugin bakes the invocation `enable` resolved, exactly
// as the claude/codex hook documents bake theirs. Judging its ownership by the
// marker comment alone left the same #1137 hole a step further along: the file
// is byte-identical to what enable wrote, so nothing looks drifted, while the
// path it names has gone with the removed nvm Node directory and every native
// call fails silently.
test("doctor flags an opencode plugin whose baked invocation no longer exists and --fix re-renders it", async () => {
  const fx = fixture();
  // A `caveman` earlier on PATH than the fixture's own, standing in for
  // ~/.nvm/versions/node/<version>/bin — the directory nvm deletes on
  // `nvm uninstall <old>`.
  const versioned = join(fx.home, ".nvm", "versions", "node", "v26.9.0", "bin");
  mkdirSync(versioned, { recursive: true });
  writeFileSync(join(versioned, "caveman"), readFileSync(join(fx.home, "bin", "caveman")), { mode: 0o755 });
  const env = { ...fx.env, PATH: `${versioned}:${fx.env.PATH}` };
  const configDir = join(fx.home, ".config", "opencode");
  mkdirSync(configDir, { recursive: true });
  writeFileSync(join(configDir, "opencode.json"), JSON.stringify({}) + "\n");

  assert.equal((await run(["enable", "opencode"], env)).code, 0);
  const pluginPath = join(configDir, "plugins", "caveman-native.js");
  // Pin the shape the health check parses: if the generator stops emitting a
  // `const command = "..."` line, the check silently verifies nothing.
  assert.match(readFileSync(pluginPath, "utf8"), /^const command = ".*v26\.9\.0.*";$/m);
  assert.equal(JSON.parse((await run(["doctor", "opencode"], env)).stdout).state, "installed");

  // The Node upgrade. The plugin's bytes do not change; its target disappears.
  rmSync(dirname(versioned), { recursive: true, force: true });
  const degraded = await run(["doctor", "opencode"], fx.env);
  assert.notEqual(degraded.code, 0, "a plugin naming a missing executable must not report healthy");
  const before = JSON.parse(degraded.stdout);
  assert.equal(before.state, "degraded");
  assert.equal(before.components.lifecycle_hooks, false);

  const fixed = await run(["doctor", "opencode", "--fix"], fx.env);
  assert.equal(fixed.code, 0, fixed.stderr);
  assert.equal(JSON.parse(fixed.stdout).fix.result, "repaired");
  assert.equal(JSON.parse(fixed.stdout).state, "installed");
  assert.doesNotMatch(readFileSync(pluginPath, "utf8"), /v26\.9\.0/);
});

// Voice skills ride along with the Claude/Codex native install. Explicit
// CLAUDE_CONFIG_DIR: the fixture env inherits the host's, and this must never
// land in a real config dir.
function voiceFixture() {
  const fx = fixture();
  const configDir = join(fx.home, "claude-config");
  const env = { ...fx.env, CLAUDE_CONFIG_DIR: configDir, CODEX_HOME: join(fx.home, "codex-home"), HERMES_HOME: "" };
  const skill = (name, root = configDir) => join(root, "skills", name, "SKILL.md");
  return { ...fx, env, configDir, skill };
}

test("enable claude installs the voice skills and discloses the write", async () => {
  const fx = voiceFixture();
  const enabled = await run(["enable", "claude"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  for (const name of ["caveman", "ultracave", "megacave"]) {
    assert.match(readFileSync(fx.skill(name), "utf8"), new RegExp(`^---\\nname: ${name}\\n`));
    assert.ok(enabled.stderr.includes(fx.skill(name)), enabled.stderr);
  }
  assert.equal(existsSync(join(fx.home, ".claude", "skills")), false, "CLAUDE_CONFIG_DIR must be honored");

  const disabled = await run(["disable", "claude"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  // disable turns off routing and hooks; the skills are the user's and stay.
  for (const name of ["caveman", "ultracave", "megacave"]) {
    assert.match(readFileSync(fx.skill(name), "utf8"), new RegExp(`^---\\nname: ${name}\\n`));
  }
});

test("enable codex installs the voice skills under CODEX_HOME; hermes installs none", async () => {
  const fx = voiceFixture();
  mkdirSync(join(fx.home, "codex-home"));
  const codex = await run(["enable", "codex"], fx.env);
  assert.equal(codex.code, 0, codex.stderr);
  assert.ok(existsSync(fx.skill("caveman", join(fx.home, "codex-home"))));
  assert.equal(existsSync(join(fx.home, ".codex", "skills")), false, "CODEX_HOME must be honored");
  const hermes = await run(["enable", "hermes"], fx.env);
  assert.equal(hermes.code, 0, hermes.stderr);
  assert.doesNotMatch(hermes.stderr, /voice skills/);
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "hermes.voice-skills.json")), false);
});

test("a pre-existing voice skill is never clobbered and survives disable", async () => {
  const fx = voiceFixture();
  mkdirSync(dirname(fx.skill("caveman")), { recursive: true });
  writeFileSync(fx.skill("caveman"), "mine\n");
  const enabled = await run(["enable", "claude"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  assert.equal(readFileSync(fx.skill("caveman"), "utf8"), "mine\n");
  assert.equal(enabled.stderr.includes(fx.skill("caveman")), false, "must not claim a file it did not write");
  assert.ok(existsSync(fx.skill("ultracave")));
  assert.equal((await run(["disable", "claude"], fx.env)).code, 0);
  assert.equal(readFileSync(fx.skill("caveman"), "utf8"), "mine\n");
  assert.ok(existsSync(fx.skill("ultracave")));
});

test("editing or deleting a voice skill never degrades the integration or blocks enable", async () => {
  const fx = voiceFixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  writeFileSync(fx.skill("caveman"), "pixelized\n");
  rmSync(dirname(fx.skill("megacave")), { recursive: true });
  const doctor = await run(["doctor", "claude"], fx.env);
  assert.equal(doctor.code, 0, doctor.stderr);
  assert.equal(JSON.parse(doctor.stdout).state, "installed");
  const again = await run(["enable", "claude"], fx.env);
  assert.equal(again.code, 0, again.stderr);
  assert.match(again.stderr, /already enabled/);
  assert.equal(readFileSync(fx.skill("caveman"), "utf8"), "pixelized\n");
  assert.equal(existsSync(fx.skill("megacave")), false, "a deleted skill is not written back");
});

test("enable on an install that predates voice skills picks them up once", async () => {
  const fx = voiceFixture();
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  rmSync(join(fx.configDir, "skills"), { recursive: true });
  unlinkSync(join(fx.home, ".caveman", "integrations", "claude.voice-skills.json"));
  const again = await run(["enable", "claude"], fx.env);
  assert.equal(again.code, 0, again.stderr);
  assert.match(again.stderr, /already enabled/);
  assert.ok(existsSync(fx.skill("caveman")));
});

test("a voice-skill write failure does not fail enable", async () => {
  const fx = voiceFixture();
  mkdirSync(fx.configDir, { recursive: true });
  writeFileSync(join(fx.configDir, "skills"), "not a directory\n");
  const enabled = await run(["enable", "claude"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  assert.match(enabled.stderr, /voice skills not installed/);
  assert.equal(JSON.parse((await run(["doctor", "claude"], fx.env)).stdout).state, "installed");
});

test("enable codex skips a voice skill the Skills CLI already put in ~/.agents/skills", async () => {
  const fx = voiceFixture();
  mkdirSync(join(fx.home, "codex-home"));
  mkdirSync(join(fx.home, ".agents", "skills", "caveman"), { recursive: true });
  writeFileSync(join(fx.home, ".agents", "skills", "caveman", "SKILL.md"), "from skills cli\n");
  const codex = await run(["enable", "codex"], fx.env);
  assert.equal(codex.code, 0, codex.stderr);
  assert.equal(existsSync(fx.skill("caveman", join(fx.home, "codex-home"))), false);
  assert.ok(existsSync(fx.skill("ultracave", join(fx.home, "codex-home"))));
});

test("routing on puts Auto in Claude's and OpenCode's pickers; disable takes it out", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".caveman"), { recursive: true });
  writeFileSync(join(fx.home, ".caveman", "cloud.json"), JSON.stringify({ modules: { routing: true }, baseURL: "https://api.caveman.so", tokenStore: "file" }) + "\n");
  mkdirSync(join(fx.home, ".config", "opencode"), { recursive: true });
  const opencodePath = join(fx.home, ".config", "opencode", "opencode.json");
  writeFileSync(opencodePath, JSON.stringify({ provider: { anthropic: { models: { mine: { name: "Mine" } } } } }, null, 2) + "\n");
  const settingsPath = join(fx.home, ".claude", "settings.json");
  mkdirSync(join(fx.home, ".claude"), { recursive: true });
  writeFileSync(settingsPath, JSON.stringify({ env: { KEEP: "yes" } }) + "\n");

  for (const agent of ["claude", "opencode"]) {
    const out = await run(["enable", agent], fx.env);
    assert.equal(out.code, 0, out.stderr);
  }
  const env = JSON.parse(readFileSync(settingsPath, "utf8")).env;
  assert.equal(env.ANTHROPIC_CUSTOM_MODEL_OPTION, "caveman-auto[1m]", "the [1m] id gives Auto a 1M window in Claude Code");
  assert.equal(env.ANTHROPIC_CUSTOM_MODEL_OPTION_NAME, "Auto");
  assert.equal(env.ANTHROPIC_CUSTOM_MODEL_OPTION_DESCRIPTION, "Caveman pick model + effort each turn. Hard ask, big brain. Easy ask, save rocks.");
  assert.equal(env.ANTHROPIC_CUSTOM_MODEL_OPTION_SUPPORTED_CAPABILITIES, "effort,max_effort,xhigh_effort,thinking,adaptive_thinking,interleaved_thinking");
  const providers = JSON.parse(readFileSync(opencodePath, "utf8")).provider;
  for (const id of ["openai", "anthropic"]) assert.equal(providers[id].models["caveman-auto"].name, "Auto", id);
  assert.equal(providers.anthropic.models["caveman-auto"].limit.context, 1000000, "Opus and Sonnet 5.5 run at 1M");
  assert.equal(providers.openai.models["caveman-auto"].limit.context, 872000, "the most a ChatGPT login serves");
  assert.equal(providers.anthropic.models.mine.name, "Mine");
  assert.equal(providers["opencode-go"].models?.["caveman-auto"], undefined, "Auto runs on OpenAI and Anthropic only");
  // Ownership is the journal, not byte-equality: an entry the user tuned still goes.
  const tuned = JSON.parse(readFileSync(opencodePath, "utf8"));
  tuned.provider.openai.models["caveman-auto"].limit = { context: 1, output: 1 };
  writeFileSync(opencodePath, JSON.stringify(tuned, null, 2) + "\n");

  for (const agent of ["claude", "opencode"]) {
    const out = await run(["disable", agent], fx.env);
    assert.equal(out.code, 0, out.stderr);
  }
  assert.deepEqual(JSON.parse(readFileSync(settingsPath, "utf8")), { env: { KEEP: "yes" } });
  assert.deepEqual(JSON.parse(readFileSync(opencodePath, "utf8")), { provider: { anthropic: { models: { mine: { name: "Mine" } } } } });
});

test("routing off, or a custom option of the user's own, adds no Auto", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".claude"), { recursive: true });
  const settingsPath = join(fx.home, ".claude", "settings.json");
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  assert.doesNotMatch(readFileSync(settingsPath, "utf8"), /CUSTOM_MODEL_OPTION/);
  assert.equal((await run(["disable", "claude"], fx.env)).code, 0);

  mkdirSync(join(fx.home, ".caveman"), { recursive: true });
  writeFileSync(join(fx.home, ".caveman", "cloud.json"), JSON.stringify({ modules: { routing: true }, baseURL: "https://api.caveman.so", tokenStore: "file" }) + "\n");
  writeFileSync(settingsPath, JSON.stringify({ env: { ANTHROPIC_CUSTOM_MODEL_OPTION: "my-model" } }) + "\n");
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  const env = JSON.parse(readFileSync(settingsPath, "utf8")).env;
  assert.equal(env.ANTHROPIC_CUSTOM_MODEL_OPTION, "my-model");
  assert.equal(env.ANTHROPIC_CUSTOM_MODEL_OPTION_NAME, undefined);
  assert.equal((await run(["disable", "claude"], fx.env)).code, 0);
  assert.equal(JSON.parse(readFileSync(settingsPath, "utf8")).env.ANTHROPIC_CUSTOM_MODEL_OPTION, "my-model");
});

test("Auto follows the login: logout takes it out of Claude Code's settings", async () => {
  const fx = fixture();
  const server = createHttpServer((req, res) => { res.writeHead(200, { "content-type": "application/json" }); res.end("{}"); });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  try {
    const baseURL = `http://127.0.0.1:${server.address().port}`;
    mkdirSync(join(fx.home, ".caveman"), { recursive: true });
    writeFileSync(join(fx.home, ".caveman", "cloud.json"), JSON.stringify({ modules: { routing: true }, baseURL, token: "tok" }) + "\n");
    const settingsPath = join(fx.home, ".claude", "settings.json");
    assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
    assert.equal(JSON.parse(readFileSync(settingsPath, "utf8")).env.ANTHROPIC_CUSTOM_MODEL_OPTION, "caveman-auto[1m]");
    const out = await run(["logout"], { ...fx.env, CAVE_NO_KEYCHAIN: "1" });
    assert.equal(out.code, 0, out.stderr);
    assert.equal(JSON.parse(readFileSync(settingsPath, "utf8")).env.ANTHROPIC_CUSTOM_MODEL_OPTION, undefined, "signed out: no Auto");
    assert.equal(JSON.parse(readFileSync(settingsPath, "utf8")).env.ANTHROPIC_BASE_URL, "http://127.0.0.1:8787/w/claude", "the rest of the wiring stays");
  } finally {
    server.close();
  }
});

test("a Claude Code lane that bypasses the proxy gets no Auto", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".caveman"), { recursive: true });
  writeFileSync(join(fx.home, ".caveman", "cloud.json"), JSON.stringify({ modules: { routing: true }, baseURL: "https://api.caveman.so", tokenStore: "file" }) + "\n");
  mkdirSync(join(fx.home, ".claude"), { recursive: true });
  const settingsPath = join(fx.home, ".claude", "settings.json");
  writeFileSync(settingsPath, JSON.stringify({ env: { CLAUDE_CODE_USE_BEDROCK: "1" } }) + "\n");
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  assert.doesNotMatch(readFileSync(settingsPath, "utf8"), /CUSTOM_MODEL_OPTION/);
});

const signedInRouting = (fx, extra = {}) => {
  mkdirSync(join(fx.home, ".caveman"), { recursive: true });
  writeFileSync(join(fx.home, ".caveman", "cloud.json"), JSON.stringify({ modules: { routing: true }, baseURL: "https://api.caveman.so", tokenStore: "file", ...extra }) + "\n");
};

test("a saved choice of Auto goes on disable: Claude Code, OpenCode and Codex", async () => {
  const fx = fixture();
  signedInRouting(fx);
  for (const agent of ["claude", "opencode", "codex"]) assert.equal((await run(["enable", agent], fx.env)).code, 0, agent);
  const claudePath = join(fx.home, ".claude", "settings.json");
  const claude = JSON.parse(readFileSync(claudePath, "utf8"));
  writeFileSync(claudePath, JSON.stringify({ ...claude, model: "caveman-auto", theme: "dark" }, null, 2) + "\n");
  const opencodePath = join(fx.home, ".config", "opencode", "opencode.json");
  writeFileSync(opencodePath, JSON.stringify({ ...JSON.parse(readFileSync(opencodePath, "utf8")), model: "openai/caveman-auto" }, null, 2) + "\n");
  const codexPath = join(fx.home, ".codex", "config.toml");
  writeFileSync(codexPath, `model = "caveman-auto"\n` + readFileSync(codexPath, "utf8") + `\n[profiles.x]\nmodel = "caveman-auto"\n`);
  for (const agent of ["claude", "opencode", "codex"]) {
    const out = await run(["disable", agent], fx.env);
    assert.equal(out.code, 0, `${agent}: ${out.stderr}`);
  }
  const after = JSON.parse(readFileSync(claudePath, "utf8"));
  assert.equal(after.model, undefined);
  assert.equal(after.theme, "dark");
  if (existsSync(opencodePath)) assert.equal(JSON.parse(readFileSync(opencodePath, "utf8")).model, undefined);
  const codex = readFileSync(codexPath, "utf8");
  assert.ok(!codex.startsWith('model = "caveman-auto"'), codex);
  assert.match(codex, /\[profiles\.x\]\nmodel = "caveman-auto"/, "only the top-level choice goes");
});

test("logout takes Auto and a saved choice of it out without any binary on PATH", async () => {
  const fx = fixture();
  const server = createHttpServer((req, res) => { res.writeHead(200, { "content-type": "application/json" }); res.end("{}"); });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  try {
    mkdirSync(join(fx.home, ".caveman"), { recursive: true });
    writeFileSync(join(fx.home, ".caveman", "cloud.json"), JSON.stringify({ modules: { routing: true }, baseURL: `http://127.0.0.1:${server.address().port}`, token: "tok" }) + "\n");
    assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
    const settingsPath = join(fx.home, ".claude", "settings.json");
    writeFileSync(settingsPath, JSON.stringify({ ...JSON.parse(readFileSync(settingsPath, "utf8")), model: "caveman-auto[1m]" }, null, 2) + "\n");
    const out = await run(["logout"], { ...fx.env, CAVE_NO_KEYCHAIN: "1", PATH: "/usr/bin:/bin", CAVEMAN_MCP_BIN: "/missing", CAVEMAN_PROXY_BIN: "/missing" });
    assert.equal(out.code, 0, out.stderr);
    const settings = JSON.parse(readFileSync(settingsPath, "utf8"));
    assert.equal(settings.env.ANTHROPIC_CUSTOM_MODEL_OPTION, undefined);
    assert.equal(settings.model, undefined);
    assert.equal((await run(["disable", "claude"], fx.env)).code, 0, "the journal still reverses cleanly");
  } finally {
    server.close();
  }
});

test("a commented settings.json enables, and a third-party Anthropic upstream gets no Auto", async () => {
  const fx = fixture();
  signedInRouting(fx);
  mkdirSync(join(fx.home, ".claude"), { recursive: true });
  const settingsPath = join(fx.home, ".claude", "settings.json");
  writeFileSync(settingsPath, '{\n  // mine\n  "env": { "KEEP": "yes" },\n}\n');
  const out = await run(["enable", "claude"], fx.env);
  assert.equal(out.code, 0, out.stderr);
  assert.equal(JSON.parse(readFileSync(settingsPath, "utf8")).env.ANTHROPIC_CUSTOM_MODEL_OPTION, "caveman-auto[1m]");
  assert.equal((await run(["disable", "claude"], fx.env)).code, 0);
  writeFileSync(join(fx.home, ".caveman", "caveman.yaml"), "providers:\n  anthropic:\n    base_url: https://gateway.example.com\n");
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  assert.doesNotMatch(readFileSync(settingsPath, "utf8"), /CUSTOM_MODEL_OPTION/);
});

// What login and logout run once the credential is stored or gone.
const syncAuto = (env) => new Promise((resolve, reject) => {
  const child = spawn(process.execPath, ["--input-type=module", "-e", `const cli = await import(${JSON.stringify(pathToFileURL(cli).href)}); cli.syncAutoEntries();`], { env });
  let stderr = "";
  child.stderr.on("data", (chunk) => (stderr += chunk));
  child.on("exit", (code) => resolve({ code, stderr }));
  child.on("error", reject);
});

test("OpenCode's saved Auto goes with its own provider's entry, not only with the last one", async () => {
  const fx = fixture();
  signedInRouting(fx);
  assert.equal((await run(["enable", "opencode"], fx.env)).code, 0);
  const opencodePath = join(fx.home, ".config", "opencode", "opencode.json");
  const read = () => JSON.parse(readFileSync(opencodePath, "utf8"));
  const save = (model) => writeFileSync(opencodePath, JSON.stringify({ ...read(), model }, null, 2) + "\n");
  // OpenAI now goes to a third party, which cannot serve Auto; Anthropic still can.
  writeFileSync(join(fx.home, ".caveman", "caveman.yaml"), "providers:\n  openai:\n    base_url: https://gateway.example.com/v1\n");
  save("anthropic/caveman-auto");
  let out = await syncAuto(fx.env);
  assert.equal(out.code, 0, out.stderr);
  assert.equal(read().model, "anthropic/caveman-auto", "a provider that still offers Auto keeps the choice");
  assert.equal(read().provider.openai.models?.["caveman-auto"], undefined);
  assert.equal(read().provider.anthropic.models["caveman-auto"].name, "Auto");
  writeFileSync(join(fx.home, ".caveman", "caveman.yaml"), "");
  assert.equal((await syncAuto(fx.env)).code, 0);
  save("openai/caveman-auto");
  writeFileSync(join(fx.home, ".caveman", "caveman.yaml"), "providers:\n  openai:\n    base_url: https://gateway.example.com/v1\n");
  out = await syncAuto(fx.env);
  assert.equal(out.code, 0, out.stderr);
  assert.equal(read().model, undefined, "Auto left OpenAI: the saved choice of it goes too");
  assert.equal(read().provider.anthropic.models["caveman-auto"].name, "Auto");
});

test("a sync that changes nothing leaves the user's layout and comments alone", async () => {
  const fx = fixture();
  signedInRouting(fx);
  for (const agent of ["claude", "opencode"]) assert.equal((await run(["enable", agent], fx.env)).code, 0, agent);
  for (const path of [join(fx.home, ".claude", "settings.json"), join(fx.home, ".config", "opencode", "opencode.json")]) {
    // The same values, one line, with a comment: not JSON.stringify(…, 2).
    const mine = `// mine\n${JSON.stringify(JSON.parse(readFileSync(path, "utf8")))}\n`;
    writeFileSync(path, mine);
    const out = await syncAuto(fx.env);
    assert.equal(out.code, 0, out.stderr);
    assert.equal(out.stderr, "");
    assert.equal(readFileSync(path, "utf8"), mine, path);
  }
});

for (const [name, enabledSignedIn] of [["login", false], ["logout", true]]) {
  test(`disable after a ${name} sync keeps what the user added since enable`, async () => {
    const fx = fixture();
    const signedOut = () => writeFileSync(join(fx.home, ".caveman", "cloud.json"), "{}\n");
    signedInRouting(fx);
    if (!enabledSignedIn) signedOut();
    const settingsPath = join(fx.home, ".claude", "settings.json");
    const opencodePath = join(fx.home, ".config", "opencode", "opencode.json");
    mkdirSync(dirname(settingsPath), { recursive: true });
    mkdirSync(dirname(opencodePath), { recursive: true });
    writeFileSync(settingsPath, JSON.stringify({ theme: "dark" }) + "\n");
    writeFileSync(opencodePath, JSON.stringify({ theme: "system" }) + "\n");
    for (const agent of ["claude", "opencode"]) assert.equal((await run(["enable", agent], fx.env)).code, 0, agent);
    // What the user and the agent add after enable.
    const mine = { permissions: { allow: ["Bash(npm test)"] }, statusLine: { type: "command", command: "mine" } };
    writeFileSync(settingsPath, JSON.stringify({ ...JSON.parse(readFileSync(settingsPath, "utf8")), ...mine }, null, 2) + "\n");
    writeFileSync(opencodePath, JSON.stringify({ ...JSON.parse(readFileSync(opencodePath, "utf8")), keybinds: { leader: "ctrl+x" } }, null, 2) + "\n");
    if (enabledSignedIn) signedOut(); else signedInRouting(fx);
    const synced = await syncAuto(fx.env);
    assert.equal(synced.code, 0, synced.stderr);
    assert.equal(/caveman-auto/.test(readFileSync(settingsPath, "utf8")), !enabledSignedIn, "the sync rewrote settings.json");
    assert.equal(/caveman-auto/.test(readFileSync(opencodePath, "utf8")), !enabledSignedIn, "the sync rewrote opencode.json");
    for (const agent of ["claude", "opencode"]) {
      const out = await run(["doctor", agent], fx.env);
      assert.equal(JSON.parse(out.stdout).state, "installed", `${agent}: a synced file is not a degraded install`);
    }
    for (const agent of ["claude", "opencode"]) {
      const out = await run(["disable", agent], fx.env);
      assert.equal(out.code, 0, `${agent}: ${out.stderr}`);
    }
    assert.deepEqual(JSON.parse(readFileSync(settingsPath, "utf8")), { theme: "dark", ...mine }, "settings.json keeps the user's later keys");
    assert.deepEqual(JSON.parse(readFileSync(opencodePath, "utf8")), { theme: "system", keybinds: { leader: "ctrl+x" } }, "opencode.json keeps the user's later keys");
  });
}

test("disable across profiles takes Caveman's Auto and a saved choice of it out of each, never the user's own option", async () => {
  const fx = fixture();
  signedInRouting(fx);
  const work = join(fx.home, "accounts", "work", "settings.json");
  assert.equal((await run(["enable", "claude"], { ...fx.env, CLAUDE_CONFIG_DIR: dirname(work) })).code, 0);
  const wired = JSON.parse(readFileSync(work, "utf8"));
  assert.equal(wired.env.ANTHROPIC_CUSTOM_MODEL_OPTION, "caveman-auto[1m]");
  // /model → Auto in the journaled profile, and in a copy of it no journal knows.
  writeFileSync(work, JSON.stringify({ ...wired, model: "caveman-auto[1m]", theme: "dark" }, null, 2) + "\n");
  const copy = join(fx.home, ".claude-copy", "settings.json");
  mkdirSync(dirname(copy));
  writeFileSync(copy, JSON.stringify({ ...wired, model: "caveman-auto[1m]", theme: "dark" }, null, 2) + "\n");
  const own = join(fx.home, ".claude-own", "settings.json");
  mkdirSync(dirname(own));
  const ownEnv = { ANTHROPIC_CUSTOM_MODEL_OPTION: "my-model", ANTHROPIC_CUSTOM_MODEL_OPTION_NAME: "Auto" };
  writeFileSync(own, JSON.stringify({ model: "my-model", env: { ...ownEnv, ANTHROPIC_BASE_URL: "http://127.0.0.1:8787/w/claude" } }) + "\n");

  // The shell that disables is on the default profile, not on either of them.
  const out = await run(["disable", "claude"], fx.env);
  assert.equal(out.code, 0, out.stderr);
  for (const path of [work, copy]) {
    const after = JSON.parse(readFileSync(path, "utf8"));
    assert.equal(after.env?.ANTHROPIC_BASE_URL, undefined, path);
    assert.equal(after.model, undefined, `${path}: a saved Auto would reach Anthropic directly`);
    assert.doesNotMatch(JSON.stringify(after.env ?? {}), /CUSTOM_MODEL_OPTION/, path);
    assert.equal(after.theme, "dark", path);
  }
  assert.deepEqual(JSON.parse(readFileSync(own, "utf8")), { model: "my-model", env: ownEnv });
});

test("logout clears a saved choice of Auto made in a session-only caveman claude, with no native wiring", async () => {
  const fx = fixture();
  signedInRouting(fx);
  const settingsPath = join(fx.home, ".claude", "settings.json");
  mkdirSync(dirname(settingsPath), { recursive: true });
  writeFileSync(settingsPath, JSON.stringify({ model: "caveman-auto[1m]", theme: "dark" }) + "\n");
  assert.equal((await syncAuto(fx.env)).code, 0);
  assert.equal(JSON.parse(readFileSync(settingsPath, "utf8")).model, "caveman-auto[1m]", "signed in with routing on: Auto still answers");
  writeFileSync(join(fx.home, ".caveman", "cloud.json"), "{}\n");
  const out = await syncAuto(fx.env);
  assert.equal(out.code, 0, out.stderr);
  assert.deepEqual(JSON.parse(readFileSync(settingsPath, "utf8")), { theme: "dark" });
  writeFileSync(settingsPath, '// mine\n{"model":"opus"}\n');
  assert.equal((await syncAuto(fx.env)).code, 0);
  assert.equal(readFileSync(settingsPath, "utf8"), '// mine\n{"model":"opus"}\n', "any other choice is left alone");
});

// A config kept in a dotfiles repo stays a link, and a 0644 file stays 0644.
test("a linked or 0644 agent config keeps its link and mode through enable and disable", async () => {
  const fx = fixture();
  const dotfiles = join(fx.home, "dotfiles");
  mkdirSync(dotfiles);
  const target = join(dotfiles, "config.toml");
  writeFileSync(target, 'model = "gpt-5.5"\n');
  const link = join(fx.home, ".codex", "config.toml");
  mkdirSync(dirname(link), { recursive: true });
  symlinkSync(target, link);
  const hooks = join(fx.home, ".codex", "hooks.json");
  writeFileSync(hooks, "{}\n");
  chmodSync(hooks, 0o644);
  const enabled = await run(["enable", "codex"], fx.env);
  assert.equal(enabled.code, 0, enabled.stderr);
  assert.ok(lstatSync(link).isSymbolicLink(), "enable replaced the link with a copy");
  assert.match(readFileSync(target, "utf8"), /caveman:native-root/);
  assert.equal(statSync(hooks).mode & 0o777, 0o644);
  const disabled = await run(["disable", "codex"], fx.env);
  assert.equal(disabled.code, 0, disabled.stderr);
  assert.ok(lstatSync(link).isSymbolicLink(), "disable replaced the link with a copy");
  assert.equal(readFileSync(target, "utf8"), 'model = "gpt-5.5"\n');
  assert.equal(statSync(hooks).mode & 0o777, 0o644);
});

// OpenCode reads $XDG_CONFIG_HOME/opencode and prefers opencode.jsonc there.
test("enable opencode writes where OpenCode reads: XDG_CONFIG_HOME and opencode.jsonc", async () => {
  const fx = fixture();
  const xdg = join(fx.home, "xdg");
  const env = { ...fx.env, XDG_CONFIG_HOME: xdg };
  const configPath = join(xdg, "opencode", "opencode.jsonc");
  mkdirSync(dirname(configPath), { recursive: true });
  const original = '{\n  // mine\n  "model": "openai/gpt-5.5",\n}\n';
  writeFileSync(configPath, original);
  const enabled = await run(["enable", "opencode"], env);
  assert.equal(enabled.code, 0, enabled.stderr);
  const installed = JSON.parse(readFileSync(configPath, "utf8"));
  assert.equal(installed.model, "openai/gpt-5.5");
  assert.equal(installed.provider.openai.options.baseURL, "http://127.0.0.1:8787/w/opencode/openai/v1");
  assert.ok(existsSync(join(xdg, "opencode", "plugins", "caveman-native.js")));
  assert.equal(existsSync(join(fx.home, ".config", "opencode")), false);
  assert.equal(existsSync(join(xdg, "opencode", "opencode.json")), false);
  // Rewritten as plain JSON: the comment goes, and enable says where it is kept.
  const kept = enabled.stderr.match(/comments in \S+opencode\.jsonc were not kept; the original is saved at (\S+)/);
  assert.ok(kept, enabled.stderr);
  assert.equal(readFileSync(kept[1], "utf8"), original);
  assert.equal(JSON.parse((await run(["doctor", "opencode"], env)).stdout).state, "installed");
  assert.equal((await run(["disable", "opencode"], env)).code, 0);
  assert.equal(readFileSync(configPath, "utf8"), original);
});

// OpenCode merges config.json, then opencode.json, then opencode.jsonc (one it
// seeds itself): Caveman's route in the .jsonc would win over the user's own
// endpoint in either of the others, and send their key to the public API.
test("enable opencode finds the user's own endpoint in every global config file", async () => {
  const fx = fixture();
  const dir = join(fx.home, ".config", "opencode");
  mkdirSync(dir, { recursive: true });
  const seeded = '{\n  "$schema": "https://opencode.ai/config.json"\n}';
  writeFileSync(join(dir, "opencode.jsonc"), seeded);
  for (const name of ["opencode.json", "config.json"]) {
    const body = JSON.stringify({ provider: { openai: { options: { baseURL: "https://litellm.corp.example/v1", apiKey: "sk-corp" } } } }) + "\n";
    writeFileSync(join(dir, name), body);
    const out = await run(["enable", "opencode"], fx.env);
    assert.notEqual(out.code, 0, name);
    assert.match(out.stderr, new RegExp(`own endpoint https://litellm\\.corp\\.example/v1 \\(provider\\.openai\\.options\\.baseURL in \\S+/${name.replace(".", "\\.")}\\)`), name);
    assert.equal(readFileSync(join(dir, "opencode.jsonc"), "utf8"), seeded, name);
    assert.equal(readFileSync(join(dir, name), "utf8"), body, name);
    rmSync(join(dir, name));
  }
  // The MCP registration goes into the file OpenCode reads last, not a second one.
  const mcp = await run(["mcp", "install", "opencode"], fx.env);
  assert.equal(mcp.code, 0, mcp.stderr);
  assert.ok(JSON.parse(readFileSync(join(dir, "opencode.jsonc"), "utf8")).mcp.caveman);
  assert.equal(existsSync(join(dir, "opencode.json")), false);
  // An earlier install's entry in opencode.json goes too.
  writeFileSync(join(dir, "opencode.json"), JSON.stringify({ theme: "system", mcp: { caveman: { type: "local", command: ["caveman-mcp"] } } }));
  assert.equal((await run(["mcp", "uninstall", "opencode"], fx.env)).code, 0);
  assert.equal(JSON.parse(readFileSync(join(dir, "opencode.jsonc"), "utf8")).mcp?.caveman, undefined);
  assert.deepEqual(JSON.parse(readFileSync(join(dir, "opencode.json"), "utf8")), { theme: "system", mcp: {} });
});

// OpenCode reads JSONC, so a commented opencode.jsonc is parsed, not skipped:
// install writes the registration (BOM kept), and uninstall takes out its entry
// and an earlier install's one in opencode.json. Comments cannot be kept; the
// original is saved and the warning says where.
test("mcp install and uninstall opencode work on a commented opencode.jsonc", async () => {
  const fx = fixture();
  const dir = join(fx.home, ".config", "opencode");
  mkdirSync(dir, { recursive: true });
  const jsonc = join(dir, "opencode.jsonc");
  const commented = '﻿{\n  // mine\n  "theme": "system",\n}\n';
  writeFileSync(jsonc, commented);
  const installed = await run(["mcp", "install", "opencode"], fx.env);
  assert.equal(installed.code, 0, installed.stderr);
  const after = readFileSync(jsonc, "utf8");
  assert.ok(after.startsWith("﻿"));
  assert.equal(JSON.parse(after.slice(1)).theme, "system");
  assert.ok(JSON.parse(after.slice(1)).mcp.caveman);
  const saved = installed.stderr.match(/comments in \S+opencode\.jsonc were not kept; the original is saved at (\S+)/)?.[1];
  assert.ok(saved, installed.stderr);
  assert.equal(readFileSync(saved, "utf8"), commented);

  writeFileSync(jsonc, '{\n  // mine\n  "mcp": { "caveman": { "type": "local", "command": ["caveman-mcp"] } }\n}\n');
  writeFileSync(join(dir, "opencode.json"), JSON.stringify({ mcp: { caveman: { type: "local", command: ["caveman-mcp"] } } }));
  const removed = await run(["mcp", "uninstall", "opencode"], fx.env);
  assert.equal(removed.code, 0, removed.stderr);
  assert.deepEqual(JSON.parse(readFileSync(jsonc, "utf8")), { mcp: {} });
  assert.deepEqual(JSON.parse(readFileSync(join(dir, "opencode.json"), "utf8")), { mcp: {} });
});

// An endpoint of the user's own (a gateway, LiteLLM, a local model) is never
// swapped for the proxy, whose upstream is the provider's public API: the
// agent's requests and key would go there. Enable names it and writes nothing.
test("enable leaves an agent on its own endpoint as is and says how to opt in", async () => {
  const fx = fixture();
  const hermesHome = join(fx.home, ".hermes");
  const cases = [
    ["codex", join(fx.home, ".codex", "config.toml"), 'model_provider = "ollama"\n', /its own endpoint ollama \(model_provider in \S+config\.toml\)/],
    ["aider", join(fx.home, ".aider.conf.yml"), "openai-api-base: \"http://localhost:1234/v1\" # LM Studio\n", /its own endpoint http:\/\/localhost:1234\/v1 \(openai-api-base in /],
    ["opencode", join(fx.home, ".config", "opencode", "opencode.json"), JSON.stringify({ provider: { anthropic: { options: { baseURL: "https://llm-gw.corp.example/anthropic", apiKey: "{env:CORP_KEY}" } } } }) + "\n", /\(provider\.anthropic\.options\.baseURL in /],
    ["gemini", join(fx.home, ".gemini", ".env"), "GOOGLE_GEMINI_BASE_URL=https://llm-gw.corp.example/gemini\n", /\(GOOGLE_GEMINI_BASE_URL in \S+\.env\)/],
    ["hermes", join(hermesHome, "config.yaml"), "model:\n  provider: custom\n  base_url: http://localhost:11434/v1\n", /\(model\.base_url in \S+config\.yaml\)/],
  ];
  for (const [agent, file, body, where] of cases) {
    mkdirSync(dirname(file), { recursive: true });
    writeFileSync(file, body);
    const out = await run(["enable", agent], { ...fx.env, HERMES_HOME: hermesHome });
    assert.notEqual(out.code, 0, agent);
    assert.match(out.stderr, where, agent);
    assert.match(out.stderr, new RegExp(`was left as is\\. To route it through Caveman anyway, remove \\S+ there and run \`caveman enable ${agent}\``), agent);
    assert.equal(readFileSync(file, "utf8"), body, agent);
    assert.equal(existsSync(join(fx.home, ".caveman", "integrations", `${agent}.json`)), false, agent);
  }
  // `--detected` says so for each and goes on to wire the rest.
  const detected = await run(["enable", "--detected"], { ...fx.env, HERMES_HOME: hermesHome });
  assert.equal(detected.code, 0, detected.stderr);
  assert.equal(detected.stderr.match(/was left as is/g)?.length, cases.length, detected.stderr);
  assert.ok(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")));
  // Codex's built-in provider takes its endpoint from the shell, and Caveman's
  // provider would replace it.
  writeFileSync(cases[0][1], "");
  const shell = await run(["enable", "codex"], { ...fx.env, OPENAI_BASE_URL: "https://user:secret@llm-gw.corp.example/v1?key=k" });
  assert.notEqual(shell.code, 0);
  assert.match(shell.stderr, /its own endpoint https:\/\/llm-gw\.corp\.example\/v1 \(OPENAI_BASE_URL in your shell\).* remove OPENAI_BASE_URL from your shell and run `caveman enable codex`/);
  assert.doesNotMatch(shell.stderr, /secret|key=k/, "credentials in the URL are not printed");
  // Not the user's own: the provider's public API, where the proxy sends it
  // anyway, and the gateway a wrapped shell exports, with or without a route.
  for (const value of ["https://api.openai.com/v1", "http://127.0.0.1:8787", "http://127.0.0.1:8787/w/codex"]) {
    const out = await run(["enable", "codex"], { ...fx.env, OPENAI_BASE_URL: value });
    assert.equal(out.code, 0, `${value}: ${out.stderr}`);
    assert.equal((await run(["disable", "codex"], fx.env)).code, 0, value);
  }
});

// An install from before this check routes the user's own endpoint; a repair
// must not call that "left as is".
test("repairing an earlier install over the user's own endpoint says how to put it back", async () => {
  const fx = fixture();
  const settingsPath = join(fx.home, ".claude", "settings.json");
  mkdirSync(dirname(settingsPath), { recursive: true });
  writeFileSync(settingsPath, "{}\n");
  assert.equal((await run(["enable", "claude"], fx.env)).code, 0);
  // Rewind the journal to what an earlier enable over a gateway recorded.
  const journalPath = join(fx.home, ".caveman", "integrations", "claude.json");
  const journal = JSON.parse(readFileSync(journalPath, "utf8"));
  const op = journal.operations.find((item) => item.kind === "claude-settings");
  const original = JSON.stringify({ env: { ANTHROPIC_BASE_URL: "https://llm-gw.corp.example/anthropic" } }) + "\n";
  writeFileSync(op.backup, original);
  op.before_sha256 = `sha256:${createHash("sha256").update(original).digest("hex")}`;
  op.owned.previous_route = "https://llm-gw.corp.example/anthropic";
  writeFileSync(journalPath, JSON.stringify(journal, null, 2));
  const wired = readFileSync(settingsPath, "utf8");
  // A moved runtime port makes the next enable repair the route.
  const out = await run(["enable", "claude"], { ...fx.env, CAVE_GATEWAY_URL: "http://127.0.0.1:8799" });
  assert.notEqual(out.code, 0);
  assert.match(out.stderr, /was routed through Caveman before, over its own endpoint https:\/\/llm-gw\.corp\.example\/anthropic.* Run `caveman disable claude` to put that endpoint back/);
  assert.equal(readFileSync(settingsPath, "utf8"), wired);
  assert.equal((await run(["disable", "claude"], fx.env)).code, 0);
  assert.equal(readFileSync(settingsPath, "utf8"), original);
});

// Gemini CLI reads the first .env walking up from where it runs; the global
// one holding Caveman's route is skipped in a folder that has its own.
test("doctor gemini warns where a project .env or the shell overrides Caveman's route", async () => {
  const fx = fixture();
  assert.equal((await run(["enable", "gemini"], fx.env)).code, 0);
  const project = join(fx.home, "project");
  mkdirSync(project);
  const doctor = (env, cwd) => JSON.parse(spawnSync(process.execPath, [cli, "doctor", "gemini"], { env, cwd, encoding: "utf8" }).stdout);
  assert.deepEqual(doctor(fx.env, project).warnings, []);
  // An untrusted folder skips the global .env too; doctor says how to trust it.
  assert.match(doctor(fx.env, project).trust, /folder you have not trusted.*\/permissions/);
  writeFileSync(join(project, ".env"), "FOO=bar\n");
  assert.match(doctor(fx.env, project).warnings.join("\n"), /Gemini CLI reads \S+project\/\.env here instead of \S+\.gemini\/\.env/);
  writeFileSync(join(project, ".env"), "FOO=bar\nGOOGLE_GEMINI_BASE_URL=http://127.0.0.1:8787/w/gemini\n");
  assert.deepEqual(doctor(fx.env, project).warnings, []);
  assert.match(doctor({ ...fx.env, GOOGLE_GEMINI_BASE_URL: "https://llm-gw.corp.example" }, fx.home).warnings.join("\n"), /takes GOOGLE_GEMINI_BASE_URL from your shell/);
  // A virtualenv named .env is still the first hit; it must not crash doctor.
  rmSync(join(project, ".env"));
  mkdirSync(join(project, ".env"));
  assert.match(doctor(fx.env, project).warnings.join("\n"), /Gemini CLI reads \S+project\/\.env here/);
});

// An endpoint exported after Codex or OpenCode was wired: Caveman's route in
// their config outranks it, so their key goes to the public API. Doctor and
// enable say so and how to choose; nothing is unwired behind the user's back.
test("doctor and enable name a shell endpoint the native route overrides", async () => {
  const fx = fixture();
  for (const agent of ["codex", "opencode"]) {
    assert.equal((await run(["enable", agent], fx.env)).code, 0, agent);
    const corp = { ...fx.env, OPENAI_BASE_URL: "https://litellm.corp.example/v1", OPENAI_API_KEY: "sk-corp" };
    const doctor = JSON.parse((await run(["doctor", agent], corp)).stdout);
    assert.match(doctor.warnings.join("\n"), new RegExp(`your own endpoint https://litellm\\.corp\\.example/v1 \\(OPENAI_BASE_URL in your shell\\).* Unset OPENAI_BASE_URL to keep Caveman, or run \`caveman disable ${agent}\` to use your endpoint`), agent);
    const again = await run(["enable", agent], corp);
    assert.match(again.stderr, /Unset OPENAI_BASE_URL to keep Caveman/, agent);
    assert.ok(existsSync(join(fx.home, ".caveman", "integrations", `${agent}.json`)), agent);
    // Without the shell endpoint nothing about it remains (Codex still notes its /hooks trust).
    assert.doesNotMatch(JSON.parse((await run(["doctor", agent], fx.env)).stdout).warnings.join("\n"), /own endpoint/, agent);
  }
});

// Windows PowerShell 5.1 saves UTF-8 with a BOM. Enable reads past it, keeps
// it, and does not mistake it for comments; disable puts the bytes back.
test("enable reads and keeps a UTF-8 BOM in each agent's JSON config", async () => {
  const fx = fixture();
  const body = '﻿{"theme":"dark"}\n';
  const files = {
    claude: [join(fx.home, ".claude", "settings.json"), join(fx.home, ".claude.json")],
    gemini: [join(fx.home, ".gemini", "settings.json")],
    codex: [join(fx.home, ".codex", "hooks.json")],
    opencode: [join(fx.home, ".config", "opencode", "opencode.json")],
  };
  for (const [agent, paths] of Object.entries(files)) {
    for (const path of paths) {
      mkdirSync(dirname(path), { recursive: true });
      writeFileSync(path, body);
    }
    const out = await run(["enable", agent], fx.env);
    assert.equal(out.code, 0, `${agent}: ${out.stderr}`);
    assert.doesNotMatch(out.stderr, /comments in/, agent);
    for (const path of paths) {
      const text = readFileSync(path, "utf8");
      assert.ok(text.startsWith("﻿{"), path);
      assert.equal(JSON.parse(text.slice(1)).theme, "dark", path);
    }
    assert.equal((await run(["disable", agent], fx.env)).code, 0, agent);
    for (const path of paths) assert.equal(readFileSync(path, "utf8"), body, path);
  }
});

// A config linked into a read-only place (home-manager into /nix/store) cannot
// be written through: say which link and where, not a raw EACCES on a temp file.
test("enable names a linked config whose target is read-only", { skip: process.platform === "win32" || process.getuid?.() === 0 }, async () => {
  const fx = fixture();
  const store = join(fx.home, "store");
  mkdirSync(store);
  writeFileSync(join(store, "settings.json"), "{}\n");
  mkdirSync(join(fx.home, ".claude"));
  symlinkSync(join(store, "settings.json"), join(fx.home, ".claude", "settings.json"));
  chmodSync(store, 0o555);
  try {
    const out = await run(["enable", "claude"], fx.env);
    assert.notEqual(out.code, 0);
    assert.match(out.stderr, /\S+\/\.claude\/settings\.json links to \S+\/store\/settings\.json, which is read-only/);
    assert.doesNotMatch(out.stderr, /EACCES|\.tmp/);
    assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")), false);
    assert.equal(readFileSync(join(store, "settings.json"), "utf8"), "{}\n");
    // Every other agent's config is written through the link the same way.
    mkdirSync(join(fx.home, ".codex"));
    symlinkSync(join(store, "settings.json"), join(fx.home, ".codex", "hooks.json"));
    const codex = await run(["enable", "codex"], fx.env);
    assert.notEqual(codex.code, 0);
    assert.match(codex.stderr, /\S+\/\.codex\/hooks\.json links to \S+\/store\/settings\.json, which is read-only/);
    assert.doesNotMatch(codex.stderr, /EACCES|\.tmp/);
    assert.equal(existsSync(join(fx.home, ".codex", "config.toml")), false, "the other write is rolled back");
  } finally {
    chmodSync(store, 0o755);
  }
});

// #1247: a user whose Claude settings already route to a third-party
// Anthropic-protocol gateway (DeepSeek, Z.ai, a corporate relay) carries that
// gateway's credentials in the same file. enable used to overwrite the route
// unconditionally, so every later turn went to caveman's own anthropic upstream
// — api.anthropic.com — and answered "Invalid API key" with nothing naming the
// cause. The proxy already supports the configuration that keeps both
// (`providers.anthropic.base_url`), so refuse and name it rather than break a
// working install.
test("enable claude refuses to overwrite a third-party ANTHROPIC_BASE_URL", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".claude"), { recursive: true });
  const settingsPath = join(fx.home, ".claude", "settings.json");
  const original = JSON.stringify({
    env: {
      ANTHROPIC_BASE_URL: "https://api.deepseek.com/anthropic",
      ANTHROPIC_API_KEY: "sk-user-deepseek",
    },
  }, null, 2) + "\n";
  writeFileSync(settingsPath, original);

  const out = await run(["enable", "claude"], fx.env);
  assert.notEqual(out.code, 0, "enable must not silently take over a foreign route");
  assert.match(out.stderr, /ANTHROPIC_BASE_URL/);
  // v4 names the endpoint and the opt-in instead of providers.anthropic.base_url.
  assert.match(out.stderr, /its own endpoint https:\/\/api\.deepseek\.com\/anthropic .* was left as is\. To route it through Caveman anyway, remove ANTHROPIC_BASE_URL there/, "refusal must name the endpoint and the way out");
  assert.equal(readFileSync(settingsPath, "utf8"), original, "refusal must leave settings byte-identical");
  assert.equal(existsSync(join(fx.home, ".caveman", "integrations", "claude.json")), false, "refused enable must write no journal");
});

// The refusal must not catch caveman's own route: re-running enable, or an
// install whose settings already carry a caveman gateway route, is the ordinary
// idempotent path. An explicitly written-out api.anthropic.com belongs in the
// same list: the proxy's default anthropic upstream IS that host, so taking the
// route over does not change where the request lands, and refusing would block
// enable for everyone who spells the default out longhand.
test("enable claude still takes over its own route and a managed caveman gateway route", async () => {
  for (const owned of ["http://127.0.0.1:8787/w/claude", "https://gateway.caveman.so/w/claude", "https://api.anthropic.com"]) {
    const fx = fixture();
    mkdirSync(join(fx.home, ".claude"), { recursive: true });
    const settingsPath = join(fx.home, ".claude", "settings.json");
    writeFileSync(settingsPath, JSON.stringify({ env: { ANTHROPIC_BASE_URL: owned } }, null, 2) + "\n");
    const out = await run(["enable", "claude"], fx.env);
    assert.equal(out.code, 0, `${owned}: ${out.stderr}`);
    assert.equal(JSON.parse(readFileSync(settingsPath, "utf8")).env.ANTHROPIC_BASE_URL, "http://127.0.0.1:8787/w/claude");
  }
});

// The `caveman <agent>` shortcut answers an enable failure with a session-only
// wrap. For this conflict that fallback is not a lesser door but the same
// failure again — wrap redirects ANTHROPIC_BASE_URL too — so the shortcut must
// surface the refusal instead of burying it in a warning (#1247).
test("the claude shortcut does not fall back to wrap on a foreign-route conflict", async () => {
  const fx = fixture();
  mkdirSync(join(fx.home, ".claude"), { recursive: true });
  const settingsPath = join(fx.home, ".claude", "settings.json");
  const original = JSON.stringify({ env: { ANTHROPIC_BASE_URL: "https://api.deepseek.com/anthropic" } }, null, 2) + "\n";
  writeFileSync(settingsPath, original);

  const out = await run(["claude"], fx.env);
  // v4 answers this conflict by launching the agent directly on the user's
  // endpoint (agent-shortcut.runtime.mjs pins the launch itself), so the
  // shortcut succeeds; what must still hold is that the reason is on screen,
  // nothing is rerouted and the settings are untouched.
  assert.equal(out.code, 0, out.stderr);
  assert.match(out.stderr, /points at your own endpoint https:\/\/api\.deepseek\.com\/anthropic, which the proxy cannot forward to; launching directly/);
  assert.doesNotMatch(out.stderr, /using session-only wrap for this run/);
  assert.equal(readFileSync(settingsPath, "utf8"), original);
});

// Both Claude routing doors — the persistent native install and the ephemeral
// `wrap` env — restore tool search from one constant (#1361). A literal at
// either site would let the two doors drift, and only the native one is covered
// by a behavioural test, so pin the shared constant and both readers here.
test("both Claude routing doors restore tool search from the shared constant", () => {
  const source = readFileSync(join(dirname(fileURLToPath(import.meta.url)), "..", "src", "index.ts"), "utf8");
  const declarations = source.match(/^const TOOL_SEARCH_DEFAULT = .*$/gm) ?? [];
  assert.equal(declarations.length, 1, `expected one TOOL_SEARCH_DEFAULT declaration, got ${declarations.length}`);
  // Claude Code's own default with the variable unset is always-on tool search;
  // restoring the base URL must not silently move the user to threshold mode.
  assert.equal(declarations[0], 'const TOOL_SEARCH_DEFAULT = "true";');
  const writes = source.match(/ENABLE_TOOL_SEARCH = [^;\n]+/g) ?? [];
  assert.equal(writes.length, 2, `expected the native-enable and wrap writes, got ${writes.length}: ${writes}`);
  for (const write of writes) {
    assert.match(write, /TOOL_SEARCH_DEFAULT/, `a routing door writes a literal instead of the constant: ${write}`);
  }
});
