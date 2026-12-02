import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { delimiter, dirname, join } from "node:path";
import { tmpdir } from "node:os";
import { fileURLToPath } from "node:url";
import { after, before, test } from "node:test";

const cli = join(dirname(fileURLToPath(import.meta.url)), "..", "dist", "index.js");
const testDir = dirname(fileURLToPath(import.meta.url));
const copilot = join(testDir, process.platform === "win32" ? "copilot.cmd" : "copilot");
const copilotScript = join(testDir, ".copilot-launch.runtime.cjs");
const fixtureRoot = mkdtempSync(join(tmpdir(), "caveman-copilot-launch-"));
const proxyScript = join(fixtureRoot, ".copilot-proxy-state.runtime.cjs");
const proxyBin = join(fixtureRoot, process.platform === "win32" ? "caveman-proxy.cmd" : "caveman-proxy");
const nodeDir = dirname(process.execPath);
const script = `let input = "";
const args = process.argv.slice(2);
if (args[0] === "mcp" && args[1] === "get") {
  process.stdout.write(process.env.COPILOT_GET_JSON ?? "{}");
  process.exit(Number(process.env.COPILOT_GET_EXIT_CODE ?? 0));
}
process.stdin.setEncoding("utf8");
process.stdin.on("data", (chunk) => { input += chunk; });
process.stdin.on("end", () => {
  const result = {
    args,
    sentinel: process.env.COPILOT_LAUNCH_SENTINEL,
    baseUrl: process.env.ANTHROPIC_BASE_URL,
    input,
  };
  if (process.env.COPILOT_LAUNCH_CAPTURE_PROXY === "1") {
    result.providerType = process.env.COPILOT_PROVIDER_TYPE ?? null;
    result.providerBaseUrl = process.env.COPILOT_PROVIDER_BASE_URL ?? null;
    result.model = process.env.COPILOT_MODEL ?? null;
    result.apiKey = process.env.COPILOT_PROVIDER_API_KEY ?? null;
    result.providerHeaders = process.env.COPILOT_PROVIDER_HEADERS ?? null;
    result.recovery = process.env.CAVEMAN_RECOVERY ?? null;
  }
  process.stdout.write(JSON.stringify({
    ...result,
  }) + "\\n");
  process.stderr.write("copilot stderr marker\\n");
  process.exit(Number(process.env.COPILOT_EXIT_CODE ?? 0));
});
`;
const proxyStateScript = `const args = process.argv.slice(2);
if (args[0] === "version" && args[1] === "--json") {
  process.stdout.write(process.env.PROXY_VERSION_JSON ?? '{"version":"test","capabilities":["run_state"]}');
  process.exit(Number(process.env.PROXY_VERSION_EXIT_CODE ?? 0));
}
if (args[0] === "status" && args.includes("--json")) {
  process.stdout.write(process.env.PROXY_STATUS_JSON ?? "{}");
  process.exit(Number(process.env.PROXY_STATUS_EXIT_CODE ?? 0));
}
process.exit(2);
`;

before(() => {
  assert.equal(existsSync(copilot), false, "test fixture must not overwrite an existing copilot executable");
  assert.equal(existsSync(copilotScript), false, "test fixture must not overwrite an existing script");
  writeFileSync(copilotScript, script);
  writeFileSync(proxyScript, proxyStateScript);
  if (process.platform === "win32") {
    writeFileSync(copilot, `@node "%~dp0\\.copilot-launch.runtime.cjs" %*\r\n`);
    writeFileSync(proxyBin, `@node "%~dp0\\.copilot-proxy-state.runtime.cjs" %*\r\n`);
  } else {
    writeFileSync(copilot, `#!/usr/bin/env node\n${script}`, { mode: 0o755 });
    writeFileSync(proxyBin, `#!/usr/bin/env node\n${proxyStateScript}`, { mode: 0o755 });
  }
});

after(() => {
  rmSync(copilot, { force: true });
  rmSync(copilotScript, { force: true });
  rmSync(fixtureRoot, { recursive: true, force: true, maxRetries: 10, retryDelay: 50 });
});

function run(args, overrides = {}, input = "") {
  return spawnSync(process.execPath, [cli, "run", "--copilot", ...args], {
    env: {
      ...process.env,
      PATH: [testDir, nodeDir].join(delimiter),
      CAVEMAN_TELEMETRY: "0",
      DO_NOT_TRACK: "1",
      COPILOT_LAUNCH_SENTINEL: "inherited-value",
      ANTHROPIC_BASE_URL: "https://example.invalid/original",
      CAVEMAN_HOME: join(fixtureRoot, "default-caveman-home"),
      CAVEMAN_PROXY_BIN: proxyBin,
      ...overrides,
    },
    input,
    encoding: "utf8",
    timeout: 20_000,
  });
}

function readyFixture(proxyState = {}, registration = { source: "user", command: "caveman-mcp", args: [] }, mcpCapabilities = ["mcp_recovery"]) {
  const home = mkdtempSync(join(fixtureRoot, "caveman-home-"));
  const integrations = join(home, "integrations", "copilot-mcp");
  mkdirSync(integrations, { recursive: true });
  writeFileSync(join(integrations, "caveman.json"), JSON.stringify(registration));
  const mcpBin = join(home, process.platform === "win32" ? "caveman-mcp.cmd" : "caveman-mcp");
  const mcpScript = join(home, "caveman-mcp.cjs");
  const mcpSource = `const args = process.argv.slice(2);
if (args[0] === "version" && args[1] === "--json") {
  process.stdout.write(JSON.stringify({ version: "test", capabilities: ${JSON.stringify(mcpCapabilities)} }));
  process.exit(0);
}
process.exit(2);
`;
  writeFileSync(mcpScript, mcpSource);
  if (process.platform === "win32") {
    writeFileSync(mcpBin, `@node "%~dp0\\caveman-mcp.cjs" %*\r\n`);
  } else {
    writeFileSync(mcpBin, `#!/usr/bin/env node\n${mcpSource}`, { mode: 0o755 });
  }
  const status = {
    owner: "start",
    mode: "compress",
    recovery_via_mcp: true,
    provider_upstreams: { openai_compatible: "https://api.example.test/v1" },
    ...proxyState,
  };
  return {
    home,
    env: {
      CAVEMAN_HOME: home,
      CAVEMAN_PROXY_BIN: proxyBin,
      CAVEMAN_MCP_BIN: mcpBin,
      COPILOT_GET_JSON: JSON.stringify({ caveman: registration }),
      PROXY_STATUS_JSON: JSON.stringify(status),
    },
    cleanup: () => rmSync(home, { recursive: true, force: true, maxRetries: 10, retryDelay: 50 }),
  };
}

test("run --copilot forwards arguments, inherited environment, and shared stdio", () => {
  const args = ["--model", "value with spaces", "--", "-literal", "雪"];
  const result = run(args, {}, "stdin marker");

  assert.equal(result.status, 0, `${result.stderr}\n${result.error ?? ""}`);
  assert.deepEqual(JSON.parse(result.stdout), {
    args,
    sentinel: "inherited-value",
    baseUrl: "https://example.invalid/original",
    input: "stdin marker",
  });
  assert.equal(result.stderr, "copilot stderr marker\n");
});

test("run --copilot --proxy routes the child to a verified BYOK proxy without persisting credentials", () => {
  const fixture = readyFixture();
  try {
    const result = run(["--proxy", "--model", "gpt-4.1", "--", "--allow-all"], {
      ...fixture.env,
      COPILOT_LAUNCH_CAPTURE_PROXY: "1",
      COPILOT_PROVIDER_API_KEY: "provider-secret",
      COPILOT_PROVIDER_HEADERS: "X-Trace: keep",
      CAVEMAN_AUTH_TOKEN: "gateway-secret",
      CAVEMAN_RECOVERY: "",
    }, "stdin marker");

    assert.equal(result.status, 0, `${result.stderr}\n${result.error ?? ""}`);
    const child = JSON.parse(result.stdout);
    assert.deepEqual(child.args, ["--allow-all"]);
    assert.equal(child.providerType, "openai");
    assert.equal(child.providerBaseUrl, "http://127.0.0.1:8787/compat/v1");
    assert.equal(child.model, "gpt-4.1");
    assert.equal(child.apiKey, "provider-secret");
    assert.equal(child.providerHeaders, "X-Trace: keep\nx-cave-api-key: gateway-secret");
    assert.equal(child.recovery, "mcp");
    assert.equal(child.input, "stdin marker");
    assert.equal(result.stderr, "copilot stderr marker\n");
    assert.equal(existsSync(join(fixture.home, "providers.json")), false);
  } finally {
    fixture.cleanup();
  }
});

test("run --copilot --proxy refuses missing or ambiguous routing prerequisites", async (t) => {
  const cases = [
    {
      name: "explicit Copilot provider config",
      args: ["--proxy", "--model", "gpt-4.1"],
      env: { COPILOT_PROVIDERS_CONFIG: "/tmp/copilot-providers.json" },
      expected: /COPILOT_PROVIDERS_CONFIG/i,
    },
    {
      name: "MCP registration changed",
      args: ["--proxy", "--model", "gpt-4.1"],
      env: { COPILOT_GET_JSON: JSON.stringify({ caveman: { source: "user", command: "other-mcp", args: [] } }) },
      expected: /MCP/i,
    },
    {
      name: "MCP binary lacks recovery capability",
      args: ["--proxy", "--model", "gpt-4.1"],
      mcpCapabilities: [],
      expected: /mcp_recovery|setup --install/i,
    },
    {
      name: "proxy owner unknown",
      args: ["--proxy", "--model", "gpt-4.1"],
      state: { owner: "unknown" },
      expected: /proxy/i,
    },
    {
      name: "proxy in record mode",
      args: ["--proxy", "--model", "gpt-4.1"],
      state: { mode: "record" },
      expected: /compress/i,
    },
    {
      name: "proxy recovery disabled",
      args: ["--proxy", "--model", "gpt-4.1"],
      state: { recovery_via_mcp: false },
      expected: /recovery|MCP/i,
    },
    {
      name: "OpenAI-compatible upstream missing",
      args: ["--proxy", "--model", "gpt-4.1"],
      state: { provider_upstreams: {} },
      expected: /upstream|OpenAI/i,
    },
    {
      name: "model missing",
      args: ["--proxy"],
      expected: /model/i,
    },
    {
      name: "forwarded model conflicts",
      args: ["--proxy", "--model", "gpt-4.1", "--", "--model", "other-model"],
      expected: /model/i,
    },
    {
      name: "gateway and provider credentials are the same",
      args: ["--proxy", "--model", "gpt-4.1"],
      env: { COPILOT_PROVIDER_API_KEY: "shared-secret", CAVEMAN_AUTH_TOKEN: "shared-secret" },
      expected: /differ|separate/i,
    },
    {
      name: "existing gateway header conflicts",
      args: ["--proxy", "--model", "gpt-4.1"],
      env: { COPILOT_PROVIDER_HEADERS: "x-cave-api-key: another-token", CAVEMAN_AUTH_TOKEN: "gateway-secret" },
      expected: /x-cave-api-key/i,
    },
  ];

  for (const scenario of cases) {
    await t.test(scenario.name, () => {
      const fixture = readyFixture(scenario.state, undefined, scenario.mcpCapabilities);
      try {
        const result = run(scenario.args, { ...fixture.env, ...scenario.env });
        assert.notEqual(result.status, 0, `${result.stdout}\n${result.stderr}`);
        assert.match(result.stderr, scenario.expected);
        assert.doesNotMatch(result.stderr, /failed to launch copilot/i);
        assert.equal(result.stdout, "", "Copilot child must not start when proxy readiness fails");
      } finally {
        fixture.cleanup();
      }
    });
  }
});

test("run --copilot propagates a non-zero child status", () => {
  const result = run(["--fail"], { COPILOT_EXIT_CODE: "19" });

  assert.equal(result.status, 19, `${result.stderr}\n${result.error ?? ""}`);
});

test("run --copilot reports a missing executable and exits non-zero", () => {
  const result = run([], { PATH: "" });

  assert.notEqual(result.status, 0);
  assert.match(result.stderr, /copilot.*not found/i);
});
