import assert from "node:assert/strict";
import { spawn, execFileSync, spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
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

// A large tools array is what a real Copilot request carries, and it is the part
// the tool-catalog shrink can actually elide. A plain repeated message is not a
// guaranteed transform target, so the fixture uses the shape Copilot sends.
// A tool result is where a real Copilot session carries its bulk: the output of
// a shell command, a file read, a search. It is also the only part a content
// compressor will elide — a repeated prose block is not a transform target, so a
// payload without one cannot tell compression from pass-through.
function copilotToolsPayload() {
  const log = Array.from({ length: 400 }, (_, i) =>
    `2026-12-01T10:${String(i % 60).padStart(2, "0")}:00Z INFO request=req_${i} route=/api/items status=200 duration_ms=${10 + (i % 7)} user=u_${i % 5} note="processed batch entry number ${i}"`).join("\n");
  return {
    messages: [
      { role: "user", content: "Read the log and tell me what failed." },
      {
        role: "assistant",
        content: null,
        tool_calls: [{
          id: "call_1",
          type: "function",
          function: { name: "read_file", arguments: "{\"path\":\"/var/log/app.log\"}" },
        }],
      },
      { role: "tool", tool_call_id: "call_1", content: log },
      { role: "user", content: "Reply with the single word OK." },
    ],
    // The tool catalog rides along, because a real request always carries it.
    tools: Array.from({ length: 40 }, (_, index) => ({
      type: "function",
      function: {
        name: `tool_${index}`,
        description: `Tool number ${index}. ${"Reads a file and returns its contents. ".repeat(30)}`,
        parameters: {
          type: "object",
          properties: { path: { type: "string", description: "Path to read. ".repeat(20) } },
          required: ["path"],
        },
      },
    })),
  };
}

async function runCopilotSession() {

  const requests = [];
  // Both sides stamp when their event happened, and the assertion compares the
  // stamps. A boolean checked against a fixed pause was decided by process
  // scheduling: on a loaded runner the child's first write could land after the
  // pause expired even though streaming worked.
  const markerDir = mkdtempSync(join(tmpdir(), "cave-copilot-marker-"));
  const firstChunkMarker = join(markerDir, "first-chunk");
  const upstreamFinishedMarker = join(markerDir, "upstream-finished");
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
      // Hold the stream open long enough that local scheduling noise cannot
      // reorder the two events. A proxy that buffered the response would finish
      // first and fail the comparison below.
      await new Promise((resolve) => setTimeout(resolve, 3_000));
      response.write('data: {"id":"chatcmpl-test","object":"chat.completion.chunk","model":"gpt-4.1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":2,"total_tokens":14}}\n\n');
      response.end("data: [DONE]\n\n", () => {
        writeFileSync(upstreamFinishedMarker, String(Date.now()));
      });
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
  const sentPath = join(caveHome, "sent-body.json");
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
const sentBody = JSON.stringify({
  ...JSON.parse(process.env.COPILOT_E2E_PAYLOAD),
  model: process.env.COPILOT_MODEL,
  stream: true,
  stream_options: { include_usage: true },
});
fs.writeFileSync(process.env.COPILOT_E2E_SENT, sentBody);
const response = await fetch(process.env.COPILOT_PROVIDER_BASE_URL + "/chat/completions", {
  method: "POST",
  headers,
  body: sentBody,
});
const reader = response.body.getReader();
const chunks = [];
for (;;) {
  const { done, value } = await reader.read();
  if (done) break;
  if (chunks.length === 0) fs.writeFileSync(${JSON.stringify(firstChunkMarker)}, String(Date.now()));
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
      COPILOT_E2E_PAYLOAD: JSON.stringify(copilotToolsPayload()),
      COPILOT_E2E_SENT: sentPath,
      PATH: [binDir, dirname(process.execPath), process.env.PATH ?? ""].join(delimiter),
    };
    const runPromise = runCli(cli, ["run", "--copilot", "--proxy", "--model", "gpt-4.1"], {
      env,
      timeoutMs: 20_000,
    });
    const markerDeadline = Date.now() + 10_000;
    while ((!existsSync(firstChunkMarker) || !existsSync(upstreamFinishedMarker)) && Date.now() < markerDeadline) {
      if (proxy.exitCode !== null) throw new Error(`proxy exited (${proxy.exitCode}): ${proxyStderr}`);
      await new Promise((resolve) => setTimeout(resolve, 10));
    }
    const result = await runPromise;
    assert.equal(result.code, 0, `${result.stderr}\n${proxyStderr}`);
    // Compare when each side's event happened. Streaming means the client read a
    // chunk while the upstream still held the stream, so its stamp is earlier.
    const firstChunkAt = Number(readFileSync(firstChunkMarker, "utf8"));
    const upstreamFinishedAt = Number(readFileSync(upstreamFinishedMarker, "utf8"));
    assert.ok(
      firstChunkAt < upstreamFinishedAt,
      `the first SSE chunk must arrive before the upstream finishes (chunk ${firstChunkAt} >= finished ${upstreamFinishedAt})`,
    );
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

    const sentBytes = readFileSync(sentPath);
    const proxiedBytes = Buffer.from(requests[0].rawBody);

    const db = new DatabaseSync(join(caveHome, "caveman.db"), { readOnly: true });
    let request;
    try {
      const query = db.prepare(
        "SELECT provider, model, status_code, compression_eligible, recovery_handle, raw_request_sha256, transformed_request_sha256, request_tokens_before, request_tokens_after, compression_ratio, compression_tokens_before, compression_tokens_after, optimization_ids FROM requests ORDER BY id",
      );
      const deadline = Date.now() + 2_000;
      let rows = query.all();
      while (rows.length === 0 && Date.now() < deadline) {
        await new Promise((resolve) => setTimeout(resolve, 25));
        rows = query.all();
      }
      assert.equal(rows.length, 1);
      request = rows[0];
      assert.equal(request.provider, "openai_compatible");
      assert.equal(request.model, "gpt-4.1");
      assert.equal(Number(request.status_code), 200);
    } finally {
      db.close();
    }

    // A request can disclose more than one handle: the tool catalog and the tool
    // result each keep their own original. Resolve every one of them.
    const handles = String(request.recovery_handle ?? "").split(",").filter(Boolean);
    const recoveries = [];
    if (handles.length > 0) {
      const ccr = new DatabaseSync(join(caveHome, "ccr.db"), { readOnly: true });
      try {
        const query = ccr.prepare("SELECT handle, original FROM recoveries WHERE handle = ?");
        for (const handle of handles) {
          const row = query.get(handle);
          if (row) recoveries.push(row);
        }
      } finally {
        ccr.close();
      }
    }

    return { sentBytes, proxiedBytes, request, handles, recoveries, child };
  } finally {
    await stopChild(proxy);
    await closeServer(upstream);
    for (const dir of [home, caveHome, binDir, markerDir]) rmSync(dir, { recursive: true, force: true });
  }
}

function skipWithoutProxy(t) {
  if (!process.env.CAVEMAN_TEST_PROXY_BIN && !goToolchainAvailable) {
    t.skip("go toolchain not found");
    return true;
  }
  return false;
}

test("Copilot BYOK launcher transforms the request and stores a recoverable original", async (t) => {
  if (skipWithoutProxy(t)) return;
  const observed = await runCopilotSession();

  assert.equal(observed.child.status, 200);
  assert.match(observed.child.contentType, /text\/event-stream/i);
  assert.match(observed.child.body, /streamed/);
  assert.match(observed.child.body, /\[DONE\]/);

  assert.ok(
    observed.proxiedBytes.length < observed.sentBytes.length,
    `the proxy must forward fewer bytes than Copilot sent (${observed.sentBytes.length} -> ${observed.proxiedBytes.length})`,
  );
  assert.notEqual(
    observed.request.raw_request_sha256,
    observed.request.transformed_request_sha256,
    "the recorded transformed hash must differ from the original request hash",
  );
  assert.equal(Number(observed.request.compression_eligible), 1);
  assert.ok(observed.handles.length > 0, "a compressed request must disclose at least one handle");
  for (const handle of observed.handles) {
    assert.match(handle, /^ccr_[0-9a-f]{32}$/, `published handle ${handle} has the wrong shape`);
  }

  // The tool result is what a content compressor elides, so these numbers are
  // the difference between "the request was transformed" and "the bytes were
  // rearranged": only the content compressor counts the tokens it removed.
  assert.match(
    observed.request.optimization_ids ?? "",
    /caveman-compression/,
    "the content compressor must be the optimizer that ran",
  );
  const tokensBefore = Number(observed.request.compression_tokens_before);
  const tokensAfter = Number(observed.request.compression_tokens_after);
  assert.ok(tokensBefore > 0, `the content compressor must count the tokens it read (got ${tokensBefore})`);
  assert.ok(
    tokensAfter < tokensBefore,
    `the content compressor must remove tokens (${tokensBefore} -> ${tokensAfter})`,
  );
  assert.ok(
    Number(observed.request.compression_ratio) > 0,
    `a compressed request must report a non-zero ratio (got ${observed.request.compression_ratio})`,
  );
  assert.ok(
    Number(observed.request.request_tokens_after) < Number(observed.request.request_tokens_before),
    "the whole-request token count must fall too",
  );

  assert.equal(
    observed.recoveries.length,
    observed.handles.length,
    "every published handle must resolve in the local CCR store",
  );
  // Content addressing is what makes retrieval byte-exact: the handle body is the
  // first 16 bytes of the stored original's SHA-256.
  for (const recovery of observed.recoveries) {
    const digest = createHash("sha256").update(recovery.original).digest("hex");
    assert.equal(recovery.handle, `ccr_${digest.slice(0, 32)}`, `handle ${recovery.handle} is not content-addressed`);
    assert.ok(recovery.original.length > 0, `handle ${recovery.handle} stored an empty original`);
  }
  // One of the originals must be the tool result the session read. That is the
  // content compressor's work, not the tool catalog's. `original` is a blob, so
  // it needs an explicit Buffer conversion before any string test.
  const toolResults = observed.recoveries.filter((recovery) =>
    Buffer.from(recovery.original).toString("utf8").includes("processed batch entry number 0"));
  assert.equal(toolResults.length, 1, "exactly one original must be the elided tool result");
  assert.ok(
    toolResults[0].original.length > 20_000,
    `the elided tool result should be the full log (got ${toolResults[0].original.length} bytes)`,
  );
});

test("the proxy leaves the same request uncompressed when MCP recovery is off", async (t) => {
  if (skipWithoutProxy(t)) return;
  // The launcher itself refuses this state, so the proxy gate is exercised
  // directly: with no MCP recovery the agent could not fetch an elided block,
  // so the proxy must forward the request without eliding anything.
  const received = [];
  const upstream = createServer((req, res) => {
    let raw = "";
    req.setEncoding("utf8");
    req.on("data", (chunk) => (raw += chunk));
    req.on("end", () => {
      received.push(raw);
      res.writeHead(200, { "content-type": "text/event-stream", "cache-control": "no-cache" });
      res.end("data: [DONE]\n\n");
    });
  });
  await new Promise((resolve, reject) => {
    upstream.once("error", reject);
    upstream.listen(0, "127.0.0.1", resolve);
  });

  const caveHome = mkdtempSync(join(tmpdir(), "cave-copilot-norecovery-"));
  const binDir = mkdtempSync(join(tmpdir(), "cave-copilot-norecovery-bin-"));
  const proxyBin = join(binDir, process.platform === "win32" ? "caveman-proxy.exe" : "caveman-proxy");
  let proxy = null;
  try {
    const proxyPort = await freePort();
    if (process.env.CAVEMAN_TEST_PROXY_BIN) {
      copyFileSync(process.env.CAVEMAN_TEST_PROXY_BIN, proxyBin);
      chmodSync(proxyBin, 0o755);
    } else {
      execFileSync("go", ["build", "-o", proxyBin, "./proxy/cmd/caveman-proxy"], { cwd: repoRoot, stdio: "pipe" });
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

    proxy = spawn(proxyBin, ["serve"], {
      env: {
        ...process.env,
        CAVEMAN_HOME: caveHome,
        CAVEMAN_CONFIG: join(caveHome, "caveman.yaml"),
        CAVEMAN_MODE: "compress",
        CAVEMAN_LISTEN: `127.0.0.1:${proxyPort}`,
        CAVEMAN_RECOVERY: "",
        CAVEMAN_AUTH_TOKEN: "gateway-secret-token",
        CAVEMAN_PROXY_OWNER: "start",
        CAVE_SSRF_ALLOWLIST: "127.0.0.1",
        CAVEMAN_TELEMETRY: "0",
        DO_NOT_TRACK: "1",
      },
      stdio: ["ignore", "pipe", "pipe"],
    });
    let proxyStderr = "";
    proxy.stderr.setEncoding("utf8");
    proxy.stderr.on("data", (chunk) => { proxyStderr += chunk; });
    proxy.stdout.resume();
    await waitForPort(proxyPort, proxy, () => proxyStderr);

    const payload = { ...copilotToolsPayload(), model: "gpt-4.1", stream: true };
    const sent = JSON.stringify(payload);
    const response = await fetch(`http://127.0.0.1:${proxyPort}/compat/v1/chat/completions`, {
      method: "POST",
      headers: {
        authorization: "Bearer provider-secret",
        "x-cave-api-key": "gateway-secret-token",
        "content-type": "application/json",
      },
      body: sent,
    });
    await response.text();
    assert.equal(response.status, 200, `${response.status}\n${proxyStderr}`);
    assert.equal(received.length, 1);
    for (const tool of payload.tools) {
      assert.ok(
        received[0].includes(tool.function.description),
        `tool ${tool.function.name}: no description may be elided without a recovery path`,
      );
    }

    const db = new DatabaseSync(join(caveHome, "caveman.db"), { readOnly: true });
    try {
      const deadline = Date.now() + 2_000;
      let rows = [];
      while (rows.length === 0 && Date.now() < deadline) {
        rows = db.prepare("SELECT recovery_handle FROM requests ORDER BY id").all();
        if (rows.length === 0) await new Promise((resolve) => setTimeout(resolve, 25));
      }
      assert.equal(rows.length, 1);
      assert.ok(!rows[0].recovery_handle, "no handle may be published without MCP recovery");
    } finally {
      db.close();
    }
  } finally {
    await stopChild(proxy);
    await closeServer(upstream);
    for (const dir of [caveHome, binDir]) rmSync(dir, { recursive: true, force: true });
  }
});
