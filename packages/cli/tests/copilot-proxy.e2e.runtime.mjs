import assert from "node:assert/strict";
import { spawn, execFileSync, spawnSync } from "node:child_process";
import { chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { delimiter, dirname, join } from "node:path";
import { createServer } from "node:http";
import { createServer as createNetServer, connect } from "node:net";
import { fileURLToPath } from "node:url";
import { DatabaseSync } from "node:sqlite";
import { test } from "node:test";
import { runCli } from "./harness/run-cli.mjs";

const cliDir = join(dirname(fileURLToPath(import.meta.url)), "..");
const repoRoot = join(cliDir, "..", "..");
const cli = join(cliDir, "dist", "index.js");
const goToolchainAvailable = spawnSync("go", ["version"], { stdio: "ignore" }).status === 0;

function freePort() {
  return new Promise((resolve, reject) => {
    const server = createNetServer();
    server.once("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const port = server.address().port;
      server.close((error) => (error ? reject(error) : resolve(port)));
    });
  });
}

async function waitForPort(port, child, describeFailure = () => "", timeoutMs = 5_000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (child.exitCode !== null) {
      throw new Error(`proxy exited before listening (${child.exitCode})\n${describeFailure()}`);
    }
    const ready = await new Promise((resolve) => {
      const socket = connect({ host: "127.0.0.1", port });
      socket.once("connect", () => {
        socket.destroy();
        resolve(true);
      });
      socket.once("error", () => resolve(false));
    });
    if (ready) return;
    await new Promise((resolve) => setTimeout(resolve, 25));
  }
  throw new Error(`proxy port ${port} did not become ready\n${describeFailure()}`);
}

function waitForExit(child, timeoutMs) {
  return new Promise((resolve) => {
    if (child.exitCode !== null || child.signalCode !== null) return resolve(true);
    const onExit = () => {
      clearTimeout(timer);
      resolve(true);
    };
    const timer = setTimeout(() => {
      child.off("exit", onExit);
      resolve(false);
    }, timeoutMs);
    child.once("exit", onExit);
  });
}

async function stopChild(child) {
  if (!child || child.exitCode !== null || child.signalCode !== null) return;
  child.kill("SIGTERM");
  if (await waitForExit(child, 1_500)) return;
  child.kill("SIGKILL");
  await waitForExit(child, 1_500);
}

function closeServer(server) {
  return new Promise((resolve, reject) => {
    server.close((error) => (error ? reject(error) : resolve()));
  });
}

test("Copilot BYOK launcher streams through real compress proxy and records local usage", async (t) => {
  if (!process.env.CAVEMAN_TEST_PROXY_BIN && !goToolchainAvailable) return t.skip("go toolchain not found");

  const requests = [];
  let upstreamFinished = false;
  const upstream = createServer((request, response) => {
    let rawBody = "";
    request.setEncoding("utf8");
    request.on("data", (chunk) => (rawBody += chunk));
    request.on("end", async () => {
      requests.push({
        path: new URL(request.url ?? "/", "http://stub.invalid").pathname,
        authorization: request.headers.authorization,
        gatewayToken: request.headers["x-cave-api-key"],
        rawBody,
      });
      response.writeHead(200, {
        "content-type": "text/event-stream",
        "cache-control": "no-cache",
      });
      response.write('data: {"id":"chatcmpl-test","object":"chat.completion.chunk","model":"gpt-4.1","choices":[{"index":0,"delta":{"content":"streamed"},"finish_reason":null}]}\n\n');
      await new Promise((resolve) => setTimeout(resolve, 350));
      response.write('data: {"id":"chatcmpl-test","object":"chat.completion.chunk","model":"gpt-4.1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":2,"total_tokens":14}}\n\n');
      response.end("data: [DONE]\n\n", () => { upstreamFinished = true; });
    });
  });
  await new Promise((resolve, reject) => {
    upstream.once("error", reject);
    upstream.listen(0, "127.0.0.1", resolve);
  });

  const home = mkdtempSync(join(tmpdir(), "cave-copilot-home-"));
  const caveHome = mkdtempSync(join(tmpdir(), "cave-copilot-store-"));
  const binDir = mkdtempSync(join(tmpdir(), "cave-copilot-bin-"));
  const proxyBin = join(binDir, process.platform === "win32" ? "caveman-proxy.exe" : "caveman-proxy");
  const mcpBin = join(binDir, process.platform === "win32" ? "caveman-mcp.cmd" : "caveman-mcp");
  const copilotBin = join(binDir, process.platform === "win32" ? "copilot.cmd" : "copilot");
  const copilotScript = join(binDir, "copilot-e2e.cjs");
  const mcpScript = join(binDir, "caveman-mcp-e2e.cjs");
  const firstChunkMarker = join(caveHome, "first-chunk");
  const registration = { source: "user", command: "caveman-mcp", args: [] };
  let proxy = null;
  try {
    const proxyPort = await freePort();
    if (process.env.CAVEMAN_TEST_PROXY_BIN) {
      copyFileSync(process.env.CAVEMAN_TEST_PROXY_BIN, proxyBin);
      chmodSync(proxyBin, 0o755);
    } else {
      execFileSync("go", ["build", "-o", proxyBin, "./proxy/cmd/caveman-proxy"], {
        cwd: repoRoot,
        stdio: "pipe",
      });
    }

    mkdirSync(join(caveHome, "integrations", "copilot-mcp"), { recursive: true });
    writeFileSync(join(caveHome, "integrations", "copilot-mcp", "caveman.json"), JSON.stringify(registration));
    const mcpSource = `const args = process.argv.slice(2);
if (args[0] === "version" && args[1] === "--json") {
  process.stdout.write('{"version":"test","capabilities":["mcp_recovery"]}');
  process.exit(0);
}
process.exit(2);
`;
    writeFileSync(mcpScript, mcpSource);
    if (process.platform === "win32") {
      writeFileSync(mcpBin, `@node "%~dp0\\caveman-mcp-e2e.cjs" %*\r\n`);
    } else {
      writeFileSync(mcpBin, `#!/usr/bin/env node\n${mcpSource}`, { mode: 0o755 });
    }
    writeFileSync(join(caveHome, "caveman.yaml"), [
      "mode: compress",
      `listen: 127.0.0.1:${proxyPort}`,
      "upstream_proxy: off",
      "providers:",
      "  openai_compatible:",
      `    base_url: http://127.0.0.1:${upstream.address().port}/v1`,
      "",
    ].join("\n"));

    writeFileSync(copilotScript, `(async () => {
const fs = require("node:fs");
const args = process.argv.slice(2);
if (args[0] === "mcp" && args[1] === "get") {
  process.stdout.write(JSON.stringify({ caveman: ${JSON.stringify(registration)} }));
  process.exit(0);
}
const headers = { authorization: \`Bearer \${process.env.COPILOT_PROVIDER_API_KEY}\`, "content-type": "application/json" };
for (const line of (process.env.COPILOT_PROVIDER_HEADERS ?? "").split(/\\n/)) {
  const colon = line.indexOf(":");
  if (colon > 0) headers[line.slice(0, colon).trim()] = line.slice(colon + 1).trim();
}
const response = await fetch(process.env.COPILOT_PROVIDER_BASE_URL + "/chat/completions", {
  method: "POST",
  headers,
  body: JSON.stringify({
    model: process.env.COPILOT_MODEL,
    stream: true,
    stream_options: { include_usage: true },
    messages: [{ role: "user", content: "Repeated context sentence for compression. ".repeat(500) }],
  }),
});
const reader = response.body.getReader();
const chunks = [];
for (;;) {
  const { done, value } = await reader.read();
  if (done) break;
  if (chunks.length === 0) fs.writeFileSync(${JSON.stringify(firstChunkMarker)}, "received");
  chunks.push(Buffer.from(value).toString("utf8"));
}
process.stdout.write(JSON.stringify({
  status: response.status,
  contentType: response.headers.get("content-type"),
  body: chunks.join(""),
}) + "\\n");
})().catch((error) => {
  process.stderr.write(error.stack + "\\n");
  process.exitCode = 1;
});
`);
    if (process.platform === "win32") {
      writeFileSync(copilotBin, `@node "%~dp0\\copilot-e2e.cjs" %*\r\n`);
    } else {
      writeFileSync(copilotBin, `#!/usr/bin/env node\n${readFileSync(copilotScript, "utf8")}`, { mode: 0o755 });
    }

    const proxyEnv = {
      ...process.env,
      CAVEMAN_HOME: caveHome,
      CAVEMAN_CONFIG: join(caveHome, "caveman.yaml"),
      CAVEMAN_PROXY_BIN: proxyBin,
      CAVEMAN_MCP_BIN: mcpBin,
      CAVEMAN_LISTEN: `127.0.0.1:${proxyPort}`,
      CAVEMAN_MODE: "compress",
      CAVEMAN_RECOVERY: "mcp",
      CAVEMAN_AUTH_TOKEN: "gateway-secret-token",
      CAVEMAN_PROXY_OWNER: "start",
      CAVE_SSRF_ALLOWLIST: "127.0.0.1",
      CAVEMAN_TELEMETRY: "0",
      DO_NOT_TRACK: "1",
    };
    proxy = spawn(proxyBin, ["serve"], { env: proxyEnv, stdio: ["ignore", "pipe", "pipe"] });
    let proxyStderr = "";
    proxy.stderr.setEncoding("utf8");
    proxy.stderr.on("data", (chunk) => { proxyStderr += chunk; });
    proxy.stdout.resume();
    await waitForPort(proxyPort, proxy, () => proxyStderr);

    const env = {
      ...proxyEnv,
      HOME: home,
      USERPROFILE: home,
      COPILOT_PROVIDER_API_KEY: "provider-secret",
      COPILOT_GET_JSON: JSON.stringify({ caveman: registration }),
      PATH: [binDir, dirname(process.execPath), process.env.PATH ?? ""].join(delimiter),
    };
    const runPromise = runCli(cli, ["run", "--copilot", "--proxy", "--model", "gpt-4.1"], {
      env,
      timeoutMs: 20_000,
    });
    const markerDeadline = Date.now() + 5_000;
    while (!existsSync(firstChunkMarker) && Date.now() < markerDeadline) {
      if (proxy.exitCode !== null) throw new Error(`proxy exited (${proxy.exitCode}): ${proxyStderr}`);
      await new Promise((resolve) => setTimeout(resolve, 10));
    }
    const streamedBeforeUpstreamFinished = existsSync(firstChunkMarker) && !upstreamFinished;
    const result = await runPromise;
    assert.equal(result.code, 0, `${result.stderr}\n${proxyStderr}`);
    assert.ok(streamedBeforeUpstreamFinished, "Copilot must receive the first SSE chunk before upstream completes");
    const child = JSON.parse(result.stdout);
    assert.equal(child.status, 200);
    assert.match(child.contentType, /text\/event-stream/i);
    assert.match(child.body, /streamed/);
    assert.match(child.body, /\[DONE\]/);
    assert.equal(requests.length, 1);
    assert.equal(requests[0].path, "/v1/chat/completions");
    assert.equal(requests[0].authorization, "Bearer provider-secret");
    assert.equal(requests[0].gatewayToken, undefined, "gateway credential must be consumed by the proxy");
    const proxiedBody = JSON.parse(requests[0].rawBody);
    assert.equal(proxiedBody.model, "gpt-4.1");

    const db = new DatabaseSync(join(caveHome, "caveman.db"), { readOnly: true });
    try {
      const query = db.prepare("SELECT provider, model, status_code FROM requests ORDER BY id");
      const deadline = Date.now() + 2_000;
      let rows = query.all();
      while (rows.length === 0 && Date.now() < deadline) {
        await new Promise((resolve) => setTimeout(resolve, 25));
        rows = query.all();
      }
      assert.equal(rows.length, 1);
      assert.equal(rows[0].provider, "openai_compatible");
      assert.equal(rows[0].model, "gpt-4.1");
      assert.equal(Number(rows[0].status_code), 200);
    } finally {
      db.close();
    }
  } finally {
    await stopChild(proxy);
    await closeServer(upstream);
    for (const dir of [home, caveHome, binDir]) rmSync(dir, { recursive: true, force: true });
  }
});
