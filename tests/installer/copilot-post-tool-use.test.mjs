import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmodSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

// The hook runs the engine only to keep the test hermetic: a stub stands in for
// the Go binary so the contract (replace when smaller, keep otherwise) is
// deterministic and does not depend on an installed caveman-engine.

const here = dirname(fileURLToPath(import.meta.url));
// Copilot-only: lives under installer/copilot so the shared hook payload and the
// Claude checksum manifest stay free of a file only this host can use.
const hook = join(here, "..", "..", "installer", "copilot", "caveman-host-post-tool-use.js");

function fixture() {
  const root = mkdtempSync(join(tmpdir(), "cave-post-tool-"));
  const engine = join(root, process.platform === "win32" ? "engine.cmd" : "engine");
  // No shebang here: the POSIX executable prepends one, and the Windows path
  // launches it through node.
  const source = `const fs = require("node:fs");
const mode = process.env.STUB_MODE || "compress";
const input = fs.readFileSync(0, "utf8");
if (mode === "fail") { process.stderr.write("boom\\n"); process.exit(3); }
if (mode === "same") { process.stdout.write(input); process.exit(0); }
process.stdout.write(process.env.STUB_OUTPUT ?? "compressed");
process.stderr.write(JSON.stringify({ ratio: 0.9, recovery_handle: "ccr_0123456789abcdef0123456789abcdef" }) + "\\n");
`;
  const script = join(root, "engine.cjs");
  writeFileSync(script, source);
  if (process.platform === "win32") {
    writeFileSync(engine, `@node "%~dp0\\engine.cjs" %*\r\n`);
  } else {
    writeFileSync(engine, `#!/usr/bin/env node\n${source}`, { mode: 0o755 });
    chmodSync(engine, 0o755);
  }
  const run = (payload, env = {}) => {
    const result = spawnSync(process.execPath, [hook], {
      // An isolated home keeps the engine fallback path from finding a real binary.
      // The stub is a node script, so node stays on PATH; the isolated HOME keeps
      // the engine fallback from finding a real binary.
      env: {
        ...process.env,
        HOME: root,
        USERPROFILE: root,
        CAVEMAN_ENGINE_BIN: engine,
        PATH: [root, dirname(process.execPath)].join(process.platform === "win32" ? ";" : ":"),
        ...env,
      },
      input: typeof payload === "string" ? payload : JSON.stringify(payload),
      encoding: "utf8",
      timeout: 15_000,
    });
    return { ...result, json: result.stdout ? JSON.parse(result.stdout) : null };
  };
  const cleanup = () => rmSync(root, { recursive: true, force: true, maxRetries: 10, retryDelay: 50 });
  return { root, engine, run, cleanup };
}

const bigLog = Array.from({ length: 300 }, (_, i) =>
  `2026-12-01T11:${String(i % 60).padStart(2, "0")}:00Z INFO step=${i} note="repeated log line"`).join("\n");

test("a small tool result is kept untouched", () => {
  const f = fixture();
  try {
    for (const text of ["short", "x".repeat(200)]) {
      const out = f.run({ sessionId: "s", toolName: "bash", toolResult: { resultType: "success", textResultForLlm: text } });
      assert.equal(out.status, 0, out.stderr);
      assert.deepEqual(out.json, {}, "below the size floor the original must survive");
    }
  } finally {
    f.cleanup();
  }
});

test("a large tool result is replaced, keeps a recovery handle, and says so", () => {
  const f = fixture();
  try {
    const out = f.run({ sessionId: "s", toolName: "bash", toolResult: { resultType: "success", textResultForLlm: bigLog } });
    assert.equal(out.status, 0, out.stderr);
    assert.deepEqual(out.json.modifiedResult, {
      resultType: "success",
      textResultForLlm: "compressed\n[caveman: original stored as ccr_0123456789abcdef0123456789abcdef; exact text is available with the caveman_retrieve tool]",
    });
  } finally {
    f.cleanup();
  }
});

test("the VS Code snake_case payload shape is understood", () => {
  const f = fixture();
  try {
    const out = f.run({
      hook_event_name: "PostToolUse",
      session_id: "s",
      tool_name: "view",
      tool_result: { result_type: "success", text_result_for_llm: bigLog },
    });
    assert.equal(out.status, 0, out.stderr);
    assert.ok(out.json.modifiedResult, "the snake_case shape must be compressed too");
  } finally {
    f.cleanup();
  }
});

test("a result the engine cannot shrink is kept", () => {
  const f = fixture();
  try {
    const out = f.run(
      { sessionId: "s", toolName: "bash", toolResult: { resultType: "success", textResultForLlm: bigLog } },
      { STUB_MODE: "same" },
    );
    assert.equal(out.status, 0, out.stderr);
    assert.deepEqual(out.json, {}, "an unchanged payload must not be reported as modified");
  } finally {
    f.cleanup();
  }
});

test("every failure keeps the original instead of breaking the session", () => {
  const f = fixture();
  try {
    const payload = { sessionId: "s", toolName: "bash", toolResult: { resultType: "success", textResultForLlm: bigLog } };
    assert.deepEqual(f.run(payload, { STUB_MODE: "fail" }).json, {}, "a failing engine must be ignored");
    assert.deepEqual(f.run("not json").json, {}, "a malformed payload must be ignored");
    assert.deepEqual(f.run({ sessionId: "s", toolName: "bash" }).json, {}, "a missing tool result must be ignored");
    assert.deepEqual(
      f.run(payload, { CAVEMAN_ENGINE_BIN: join(f.root, "missing-engine") }).json,
      {},
      "an absent engine must be ignored",
    );
  } finally {
    f.cleanup();
  }
});

test("the size floor is configurable", () => {
  const f = fixture();
  try {
    const payload = { sessionId: "s", toolName: "bash", toolResult: { resultType: "success", textResultForLlm: "x".repeat(120) } };
    assert.deepEqual(f.run(payload).json, {}, "120 bytes is below the default floor");
    const out = f.run(payload, { CAVEMAN_COPILOT_HOOK_MIN_BYTES: "100" });
    assert.ok(out.json.modifiedResult, "a lower floor must let the same payload through");
  } finally {
    f.cleanup();
  }
});

test("only the first complete JSON object is read", () => {
  const f = fixture();
  try {
    const payload = JSON.stringify({ sessionId: "s", toolName: "bash", toolResult: { resultType: "success", textResultForLlm: bigLog } });
    // A trailing object and a never-closed tail must not change the answer.
    const out = f.run(`${payload}\n{"ignored":true}\n{"unterminated":`);
    assert.equal(out.status, 0, out.stderr);
    assert.ok(out.json.modifiedResult, "the hook must act on the first object and ignore the rest");
  } finally {
    f.cleanup();
  }
});