import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, rmSync, writeFileSync } from "node:fs";
import { delimiter, dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { after, before, test } from "node:test";

const cli = join(dirname(fileURLToPath(import.meta.url)), "..", "dist", "index.js");
const testDir = dirname(fileURLToPath(import.meta.url));
const copilot = join(testDir, process.platform === "win32" ? "copilot.cmd" : "copilot");
const copilotScript = join(testDir, ".copilot-launch.runtime.cjs");
const nodeDir = dirname(process.execPath);
const script = `let input = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", (chunk) => { input += chunk; });
process.stdin.on("end", () => {
  process.stdout.write(JSON.stringify({
    args: process.argv.slice(2),
    sentinel: process.env.COPILOT_LAUNCH_SENTINEL,
    baseUrl: process.env.ANTHROPIC_BASE_URL,
    input,
  }) + "\\n");
  process.stderr.write("copilot stderr marker\\n");
  process.exit(Number(process.env.COPILOT_EXIT_CODE ?? 0));
});
`;

before(() => {
  assert.equal(existsSync(copilot), false, "test fixture must not overwrite an existing copilot executable");
  assert.equal(existsSync(copilotScript), false, "test fixture must not overwrite an existing script");
  writeFileSync(copilotScript, script);
  if (process.platform === "win32") {
    writeFileSync(copilot, `@node "%~dp0\\.copilot-launch.runtime.cjs" %*\r\n`);
  } else {
    writeFileSync(copilot, `#!/usr/bin/env node\n${script}`, { mode: 0o755 });
  }
});

after(() => {
  rmSync(copilot, { force: true });
  rmSync(copilotScript, { force: true });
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
      ...overrides,
    },
    input,
    encoding: "utf8",
    timeout: 20_000,
  });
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

test("run --copilot propagates a non-zero child status", () => {
  const result = run(["--fail"], { COPILOT_EXIT_CODE: "19" });

  assert.equal(result.status, 19, `${result.stderr}\n${result.error ?? ""}`);
});

test("run --copilot reports a missing executable and exits non-zero", () => {
  const result = run([], { PATH: "" });

  assert.notEqual(result.status, 0);
  assert.match(result.stderr, /copilot.*not found/i);
});
